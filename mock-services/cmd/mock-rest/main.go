// Command mock-rest is a lightweight REST service used to exercise REST and
// webhook stages: inventory check/reserve/release, fulfillment and
// notifications, plus generic /api/echo and /api/status/{code} helpers.
// It persists data in its own PostgreSQL schema (default "mock_rest").
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pms-mocks/internal/common"
)

const bootstrap = `
CREATE TABLE IF NOT EXISTS inventory (
  sku TEXT PRIMARY KEY, name TEXT NOT NULL, on_hand INT NOT NULL, reserved INT NOT NULL DEFAULT 0,
  warehouse TEXT NOT NULL DEFAULT 'WH-EAST');
INSERT INTO inventory(sku,name,on_hand,warehouse) VALUES
  ('SKU-100','Widget',500,'WH-EAST'), ('SKU-200','Gadget Pro',20,'WH-WEST'),
  ('SKU-300','Discontinued Gizmo',0,'WH-EAST'), ('SKU-400','Bulk Bolt Pack',10000,'WH-CENTRAL')
ON CONFLICT (sku) DO NOTHING;
CREATE TABLE IF NOT EXISTS reservations (
  id TEXT PRIMARY KEY, order_id TEXT, items JSONB NOT NULL, status TEXT NOT NULL DEFAULT 'reserved',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS fulfillments (
  id TEXT PRIMARY KEY, order_id TEXT, idempotency_key TEXT UNIQUE, request JSONB NOT NULL, tracking_number TEXT NOT NULL,
  carrier TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'created', created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS notifications (
  id TEXT PRIMARY KEY, channel TEXT, recipient TEXT, template TEXT, payload JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now());
`

// restockSQL puts every baseline SKU back to its bootstrap stock level and
// clears reservations, so repeated test runs don't drain the warehouse.
const restockSQL = `
UPDATE inventory i SET on_hand = b.on_hand, reserved = 0
FROM (VALUES ('SKU-100',500), ('SKU-200',20), ('SKU-300',0), ('SKU-400',10000)) AS b(sku,on_hand)
WHERE i.sku = b.sku`

type server struct {
	db     *pgxpool.Pool
	apiKey string
	sim    common.Simulation
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	ctx := context.Background()
	dsn := common.Env("MOCK_DB_DSN", "host=localhost user=bushu password=default@123 dbname=pms port=5432 sslmode=disable")
	schema := common.Env("MOCK_REST_SCHEMA", "mock_rest")
	db, err := common.OpenDB(ctx, dsn, schema, bootstrap)
	if err != nil {
		slog.Error("db", "err", err)
		os.Exit(1)
	}
	s := &server{db: db, apiKey: common.Env("MOCK_API_KEY", "demo-key-123"),
		sim: common.Simulation{LatencyMS: common.EnvFloat("MOCK_LATENCY_MS", 0), ErrorRate: common.EnvFloat("MOCK_ERROR_RATE", 0)}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { common.JSON(w, 200, map[string]any{"status": "ok"}) })
	mux.HandleFunc("GET /api/inventory", s.guard(s.listInventory))
	mux.HandleFunc("GET /api/inventory/{sku}", s.guard(s.getInventory))
	mux.HandleFunc("POST /api/inventory/check", s.guard(s.checkInventory))
	mux.HandleFunc("POST /api/inventory/release", s.guard(s.releaseInventory))
	mux.HandleFunc("POST /api/fulfillment", s.guard(s.createFulfillment))
	mux.HandleFunc("GET /api/fulfillment/{id}", s.guard(s.getFulfillment))
	mux.HandleFunc("POST /api/notifications", s.guard(s.createNotification))
	mux.HandleFunc("GET /api/notifications", s.guard(s.listNotifications))
	mux.HandleFunc("POST /api/admin/restock", s.guard(s.restock))
	mux.HandleFunc("/api/echo", s.echo)
	mux.HandleFunc("/api/status/{code}", func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.PathValue("code"))
		if code < 100 || code > 599 {
			code = 400
		}
		common.JSON(w, code, map[string]any{"status": code, "message": http.StatusText(code)})
	})

	addr := common.Env("ADDR", ":9001")
	slog.Info("mock-rest listening", "addr", addr, "schema", schema)
	if err := http.ListenAndServe(addr, common.Log(mux)); err != nil {
		slog.Error("listen", "err", err)
	}
}

// guard enforces the API key (when a key header is sent or MOCK_REQUIRE_KEY=true)
// and applies latency / error simulation.
func (s *server) guard(h http.HandlerFunc) http.HandlerFunc {
	require := common.Env("MOCK_REQUIRE_KEY", "false") == "true"
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		if (require || key != "") && key != s.apiKey {
			common.JSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid API key"})
			return
		}
		if s.sim.Apply(w, r, func(w http.ResponseWriter, code int) {
			common.JSON(w, code, map[string]any{"error": "simulated failure", "status": code})
		}) {
			return
		}
		h(w, r)
	}
}

func decode(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func (s *server) listInventory(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `SELECT sku,name,on_hand,reserved,warehouse FROM inventory ORDER BY sku`)
	if err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var sku, name, wh string
		var onHand, reserved int
		_ = rows.Scan(&sku, &name, &onHand, &reserved, &wh)
		out = append(out, map[string]any{"sku": sku, "name": name, "on_hand": onHand, "reserved": reserved, "available": onHand - reserved, "warehouse": wh})
	}
	common.JSON(w, 200, map[string]any{"data": out})
}

func (s *server) getInventory(w http.ResponseWriter, r *http.Request) {
	var name, wh string
	var onHand, reserved int
	err := s.db.QueryRow(r.Context(), `SELECT name,on_hand,reserved,warehouse FROM inventory WHERE sku=$1`, r.PathValue("sku")).
		Scan(&name, &onHand, &reserved, &wh)
	if errors.Is(err, pgx.ErrNoRows) {
		common.JSON(w, 404, map[string]any{"error": "unknown sku"})
		return
	}
	common.JSON(w, 200, map[string]any{"data": map[string]any{"sku": r.PathValue("sku"), "name": name, "available": onHand - reserved, "warehouse": wh}})
}

type checkReq struct {
	OrderID string `json:"order_id"`
	Items   []struct {
		SKU      string  `json:"sku"`
		Quantity float64 `json:"quantity"`
	} `json:"items"`
	Reserve *bool `json:"reserve"`
}

// checkInventory checks stock for all items and reserves it when everything
// is available (unless reserve=false).
func (s *server) checkInventory(w http.ResponseWriter, r *http.Request) {
	var req checkReq
	if err := decode(r, &req); err != nil || len(req.Items) == 0 {
		common.JSON(w, 400, map[string]any{"error": "body must contain items[{sku,quantity}]"})
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	defer tx.Rollback(ctx)
	allOK := true
	warehouse := ""
	lines := []map[string]any{}
	for _, it := range req.Items {
		var onHand, reserved int
		var wh string
		err := tx.QueryRow(ctx, `SELECT on_hand,reserved,warehouse FROM inventory WHERE sku=$1 FOR UPDATE`, it.SKU).Scan(&onHand, &reserved, &wh)
		avail := onHand - reserved
		inStock := err == nil && float64(avail) >= it.Quantity
		if !inStock {
			allOK = false
		}
		if warehouse == "" && err == nil {
			warehouse = wh
		}
		lines = append(lines, map[string]any{"sku": it.SKU, "requested": it.Quantity, "available_qty": max(avail, 0), "in_stock": inStock, "known": err == nil})
	}
	resp := map[string]any{"order_id": req.OrderID, "available": allOK, "warehouse": warehouse, "items": lines, "checked_at": time.Now().UTC()}
	if allOK && (req.Reserve == nil || *req.Reserve) {
		id := common.RandID("RSV-", 8)
		for _, it := range req.Items {
			if _, err := tx.Exec(ctx, `UPDATE inventory SET reserved=reserved+$2 WHERE sku=$1`, it.SKU, int(it.Quantity)); err != nil {
				common.JSON(w, 500, map[string]any{"error": err.Error()})
				return
			}
		}
		items, _ := json.Marshal(req.Items)
		if _, err := tx.Exec(ctx, `INSERT INTO reservations(id,order_id,items) VALUES ($1,$2,$3)`, id, req.OrderID, items); err != nil {
			common.JSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		resp["reservation_id"] = id
	} else {
		resp["reservation_id"] = nil
	}
	if err := tx.Commit(ctx); err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	common.JSON(w, 200, resp)
}

func (s *server) releaseInventory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ReservationID string `json:"reservation_id"`
	}
	if err := decode(r, &req); err != nil || req.ReservationID == "" {
		common.JSON(w, 400, map[string]any{"error": "reservation_id is required"})
		return
	}
	ctx := r.Context()
	var itemsRaw []byte
	var status string
	err := s.db.QueryRow(ctx, `SELECT items,status FROM reservations WHERE id=$1`, req.ReservationID).Scan(&itemsRaw, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		common.JSON(w, 404, map[string]any{"error": "reservation not found", "reservation_id": req.ReservationID})
		return
	}
	if status == "reserved" {
		var items []struct {
			SKU      string  `json:"sku"`
			Quantity float64 `json:"quantity"`
		}
		_ = json.Unmarshal(itemsRaw, &items)
		for _, it := range items {
			_, _ = s.db.Exec(ctx, `UPDATE inventory SET reserved=GREATEST(reserved-$2,0) WHERE sku=$1`, it.SKU, int(it.Quantity))
		}
		_, _ = s.db.Exec(ctx, `UPDATE reservations SET status='released' WHERE id=$1`, req.ReservationID)
	}
	common.JSON(w, 200, map[string]any{"reservation_id": req.ReservationID, "status": "released"})
}

// restock resets stock levels to the bootstrap baseline (test helper).
func (s *server) restock(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := s.db.Exec(ctx, restockSQL); err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	if _, err := s.db.Exec(ctx, `UPDATE reservations SET status='expired' WHERE status='reserved'`); err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	s.listInventory(w, r)
}

var carriers = []string{"UPS", "FedEx", "DHL"}

func (s *server) createFulfillment(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := decode(r, &body); err != nil {
		common.JSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	if body["order_id"] == nil || body["order_id"] == "" {
		common.JSON(w, 422, map[string]any{"error": "order_id is required"})
		return
	}
	ctx := r.Context()
	idem := r.Header.Get("Idempotency-Key")
	if idem != "" {
		var id, tracking, carrier, created string
		err := s.db.QueryRow(ctx, `SELECT id,tracking_number,carrier,created_at::text FROM fulfillments WHERE idempotency_key=$1`, idem).Scan(&id, &tracking, &carrier, &created)
		if err == nil {
			common.JSON(w, 200, map[string]any{"fulfillment_id": id, "tracking_number": tracking, "carrier": carrier, "status": "created", "idempotent_replay": true,
				"estimated_delivery": time.Now().AddDate(0, 0, 3).Format("2006-01-02")})
			return
		}
	}
	id := common.RandID("FUL-", 8)
	tracking := "1Z" + common.RandID("", 14)
	carrier := carriers[len(id)%len(carriers)]
	if strings.Contains(strings.ToUpper(asString(body["warehouse"])), "WEST") {
		carrier = "FedEx"
	}
	raw, _ := json.Marshal(body)
	var idemArg any
	if idem != "" {
		idemArg = idem
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO fulfillments(id,order_id,idempotency_key,request,tracking_number,carrier) VALUES ($1,$2,$3,$4,$5,$6)`,
		id, asString(body["order_id"]), idemArg, raw, tracking, carrier); err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	common.JSON(w, 201, map[string]any{
		"fulfillment_id": id, "status": "created", "tracking_number": tracking, "carrier": carrier,
		"estimated_delivery": time.Now().AddDate(0, 0, 3).Format("2006-01-02"), "received": body,
	})
}

func (s *server) getFulfillment(w http.ResponseWriter, r *http.Request) {
	var orderID, tracking, carrier, status string
	var req []byte
	err := s.db.QueryRow(r.Context(), `SELECT order_id,tracking_number,carrier,status,request FROM fulfillments WHERE id=$1`, r.PathValue("id")).
		Scan(&orderID, &tracking, &carrier, &status, &req)
	if err != nil {
		common.JSON(w, 404, map[string]any{"error": "not found"})
		return
	}
	common.JSON(w, 200, map[string]any{"fulfillment_id": r.PathValue("id"), "order_id": orderID, "tracking_number": tracking, "carrier": carrier,
		"status": status, "request": json.RawMessage(req)})
}

func (s *server) createNotification(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := decode(r, &body); err != nil {
		common.JSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	id := common.RandID("NTF-", 8)
	raw, _ := json.Marshal(body)
	_, err := s.db.Exec(r.Context(), `INSERT INTO notifications(id,channel,recipient,template,payload) VALUES ($1,$2,$3,$4,$5)`,
		id, asString(body["channel"]), asString(body["to"]), asString(body["template"]), raw)
	if err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	common.JSON(w, 202, map[string]any{"notification_id": id, "status": "queued", "channel": body["channel"], "to": body["to"]})
}

func (s *server) listNotifications(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `SELECT id,channel,recipient,template,payload,created_at FROM notifications ORDER BY created_at DESC LIMIT 50`)
	if err != nil {
		common.JSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, ch, to, tpl string
		var payload []byte
		var at time.Time
		_ = rows.Scan(&id, &ch, &to, &tpl, &payload, &at)
		out = append(out, map[string]any{"id": id, "channel": ch, "to": to, "template": tpl, "payload": json.RawMessage(payload), "created_at": at})
	}
	common.JSON(w, 200, map[string]any{"data": out})
}

// echo returns the request it received (handy to test mappings).
func (s *server) echo(w http.ResponseWriter, r *http.Request) {
	if s.sim.Apply(w, r, func(w http.ResponseWriter, code int) {
		common.JSON(w, code, map[string]any{"error": "simulated failure"})
	}) {
		return
	}
	// JSON bodies come back parsed; anything else (XML, text) comes back as a string.
	var body any
	if raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20)); len(raw) > 0 {
		if json.Unmarshal(raw, &body) != nil {
			body = string(raw)
		}
	}
	headers := map[string]string{}
	for k := range r.Header {
		headers[k] = r.Header.Get(k)
	}
	common.JSON(w, 200, map[string]any{"method": r.Method, "path": r.URL.Path, "query": r.URL.Query(), "headers": headers, "body": body})
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
