// Command mock-soap emulates a legacy SOAP credit bureau / ERP.
//
//	POST /soap/credit       CheckCreditRequest  -> CheckCreditResponse
//	POST /soap/erp          GetCustomerAccountRequest -> GetCustomerAccountResponse
//	GET  /soap/credit?wsdl  WSDL document
//
// Credit profiles live in the "mock_soap" schema. Unknown customers get a
// neutral score. Supports SOAP 1.1 and 1.2 envelopes and returns SOAP Faults.
package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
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
CREATE TABLE IF NOT EXISTS credit_profiles (
  customer_id TEXT PRIMARY KEY, credit_score INT NOT NULL, credit_limit NUMERIC(14,2) NOT NULL,
  outstanding NUMERIC(14,2) NOT NULL DEFAULT 0, blacklisted BOOLEAN NOT NULL DEFAULT false);
INSERT INTO credit_profiles VALUES
  ('CUST-001', 780, 50000, 1200, false),
  ('CUST-002', 655, 10000, 2500, false),
  ('CUST-003', 420, 2000, 1900, false),
  ('CUST-004', 820, 250000, 0, false),
  ('CUST-005', 760, 40000, 500, false),
  ('CUST-006', 700, 15000, 3000, false),
  ('CUST-007', 610, 5000, 4200, false),
  ('CUST-008', 690, 8000, 0, false),
  ('CUST-666', 300, 0, 0, true)
ON CONFLICT (customer_id) DO NOTHING;
CREATE TABLE IF NOT EXISTS credit_checks (
  reference_id TEXT PRIMARY KEY, customer_id TEXT, amount NUMERIC(14,2), score INT, approved BOOLEAN,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now());
`

type server struct {
	db  *pgxpool.Pool
	sim common.Simulation
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	ctx := context.Background()
	dsn := common.Env("MOCK_DB_DSN", "host=localhost user=bushu password=default@123 dbname=pms port=5432 sslmode=disable")
	schema := common.Env("MOCK_SOAP_SCHEMA", "mock_soap")
	db, err := common.OpenDB(ctx, dsn, schema, bootstrap)
	if err != nil {
		slog.Error("db", "err", err)
		os.Exit(1)
	}
	s := &server{db: db, sim: common.Simulation{LatencyMS: common.EnvFloat("MOCK_LATENCY_MS", 0), ErrorRate: common.EnvFloat("MOCK_ERROR_RATE", 0)}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { common.JSON(w, 200, map[string]any{"status": "ok"}) })
	mux.HandleFunc("/soap/credit", s.credit)
	mux.HandleFunc("/soap/erp", s.erp)
	addr := common.Env("ADDR", ":9002")
	slog.Info("mock-soap listening", "addr", addr, "schema", schema)
	if err := http.ListenAndServe(addr, common.Log(mux)); err != nil {
		slog.Error("listen", "err", err)
	}
}

// envelope helpers -----------------------------------------------------------

// genericNode lets us read any element by local name regardless of namespace.
type genericNode struct {
	XMLName xml.Name
	Content string        `xml:",chardata"`
	Nodes   []genericNode `xml:",any"`
}

func (n *genericNode) find(local string) *genericNode {
	if strings.EqualFold(n.XMLName.Local, local) {
		return n
	}
	for i := range n.Nodes {
		if f := n.Nodes[i].find(local); f != nil {
			return f
		}
	}
	return nil
}

func (n *genericNode) text(local string) string {
	if f := n.find(local); f != nil {
		return strings.TrimSpace(f.Content)
	}
	return ""
}

func soapNS(r *http.Request) string {
	if strings.Contains(r.Header.Get("Content-Type"), "soap+xml") {
		return "http://www.w3.org/2003/05/soap-envelope"
	}
	return "http://schemas.xmlsoap.org/soap/envelope/"
}

func writeSOAP(w http.ResponseWriter, r *http.Request, status int, body string) {
	ct := "text/xml; charset=utf-8"
	if strings.Contains(r.Header.Get("Content-Type"), "soap+xml") {
		ct = "application/soap+xml; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="%s" xmlns:cr="http://pms.local/credit">
  <soap:Header/>
  <soap:Body>
%s
  </soap:Body>
</soap:Envelope>`, soapNS(r), body)
}

func fault(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	writeSOAP(w, r, status, fmt.Sprintf(`    <soap:Fault>
      <faultcode>soap:%s</faultcode>
      <faultstring>%s</faultstring>
    </soap:Fault>`, code, html.EscapeString(msg)))
}

func (s *server) parse(w http.ResponseWriter, r *http.Request) (*genericNode, bool) {
	if r.Method == http.MethodGet && r.URL.Query().Has("wsdl") {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, wsdl(r.Host))
		return nil, false
	}
	if r.Method != http.MethodPost {
		fault(w, r, 405, "Client", "use POST with a SOAP envelope")
		return nil, false
	}
	if s.sim.Apply(w, r, func(w http.ResponseWriter, code int) { fault(w, r, code, "Server", "simulated backend failure") }) {
		return nil, false
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var env genericNode
	if err := xml.Unmarshal(raw, &env); err != nil {
		fault(w, r, 400, "Client", "malformed XML: "+err.Error())
		return nil, false
	}
	return &env, true
}

// credit check ---------------------------------------------------------------

func (s *server) credit(w http.ResponseWriter, r *http.Request) {
	env, ok := s.parse(w, r)
	if !ok {
		return
	}
	if env.find("CheckCreditRequest") == nil {
		fault(w, r, 400, "Client", "expected CheckCreditRequest in Body")
		return
	}
	customer := env.text("CustomerId")
	if customer == "" {
		fault(w, r, 400, "Client", "CustomerId is required")
		return
	}
	amount, _ := strconv.ParseFloat(env.text("Amount"), 64)
	currency := env.text("Currency")
	if currency == "" {
		currency = "USD"
	}

	score, limit, outstanding, black := 600, 5000.0, 0.0, false
	err := s.db.QueryRow(r.Context(), `SELECT credit_score, credit_limit::float8, outstanding::float8, blacklisted FROM credit_profiles WHERE customer_id=$1`, customer).
		Scan(&score, &limit, &outstanding, &black)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		fault(w, r, 500, "Server", err.Error())
		return
	}
	if black {
		fault(w, r, 500, "Server", "customer "+customer+" is blacklisted")
		return
	}
	risk := "LOW"
	switch {
	case score < 500:
		risk = "HIGH"
	case score < 700:
		risk = "MEDIUM"
	}
	availableCredit := limit - outstanding
	approved := score >= 500 && amount <= availableCredit
	ref := common.RandID("CRD-", 10)
	_, _ = s.db.Exec(r.Context(), `INSERT INTO credit_checks VALUES ($1,$2,$3,$4,$5)`, ref, customer, amount, score, approved)

	writeSOAP(w, r, 200, fmt.Sprintf(`    <cr:CheckCreditResponse>
      <cr:ReferenceId>%s</cr:ReferenceId>
      <cr:CustomerId>%s</cr:CustomerId>
      <cr:CreditScore>%d</cr:CreditScore>
      <cr:RiskLevel>%s</cr:RiskLevel>
      <cr:Approved>%t</cr:Approved>
      <cr:CreditLimit>%.2f</cr:CreditLimit>
      <cr:AvailableCredit>%.2f</cr:AvailableCredit>
      <cr:RequestedAmount currency="%s">%.2f</cr:RequestedAmount>
      <cr:Reasons>
        <cr:Reason>score=%d</cr:Reason>
        <cr:Reason>available=%.2f</cr:Reason>
      </cr:Reasons>
      <cr:CheckedAt>%s</cr:CheckedAt>
    </cr:CheckCreditResponse>`, ref, html.EscapeString(customer), score, risk, approved, limit, availableCredit,
		html.EscapeString(currency), amount, score, availableCredit, time.Now().UTC().Format(time.RFC3339)))
}

// ERP account lookup -----------------------------------------------------------

func (s *server) erp(w http.ResponseWriter, r *http.Request) {
	env, ok := s.parse(w, r)
	if !ok {
		return
	}
	customer := env.text("CustomerId")
	if customer == "" {
		fault(w, r, 400, "Client", "CustomerId is required")
		return
	}
	var limit, outstanding float64
	err := s.db.QueryRow(r.Context(), `SELECT credit_limit::float8, outstanding::float8 FROM credit_profiles WHERE customer_id=$1`, customer).Scan(&limit, &outstanding)
	if errors.Is(err, pgx.ErrNoRows) {
		fault(w, r, 404, "Client", "unknown customer "+customer)
		return
	}
	writeSOAP(w, r, 200, fmt.Sprintf(`    <cr:GetCustomerAccountResponse>
      <cr:Account id="%s">
        <cr:Status>ACTIVE</cr:Status>
        <cr:PaymentTerms>NET30</cr:PaymentTerms>
        <cr:OutstandingBalance>%.2f</cr:OutstandingBalance>
        <cr:CreditLimit>%.2f</cr:CreditLimit>
      </cr:Account>
    </cr:GetCustomerAccountResponse>`, html.EscapeString(customer), outstanding, limit))
}

func wsdl(host string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<definitions name="CreditService" targetNamespace="http://pms.local/credit"
  xmlns="http://schemas.xmlsoap.org/wsdl/" xmlns:soap="http://schemas.xmlsoap.org/wsdl/soap/"
  xmlns:tns="http://pms.local/credit" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
  <types><xsd:schema targetNamespace="http://pms.local/credit">
    <xsd:element name="CheckCreditRequest"><xsd:complexType><xsd:sequence>
      <xsd:element name="CustomerId" type="xsd:string"/><xsd:element name="CustomerName" type="xsd:string" minOccurs="0"/>
      <xsd:element name="Amount" type="xsd:decimal"/><xsd:element name="Currency" type="xsd:string" minOccurs="0"/>
    </xsd:sequence></xsd:complexType></xsd:element>
    <xsd:element name="CheckCreditResponse"><xsd:complexType><xsd:sequence>
      <xsd:element name="ReferenceId" type="xsd:string"/><xsd:element name="CustomerId" type="xsd:string"/>
      <xsd:element name="CreditScore" type="xsd:int"/><xsd:element name="RiskLevel" type="xsd:string"/>
      <xsd:element name="Approved" type="xsd:boolean"/><xsd:element name="CreditLimit" type="xsd:decimal"/>
      <xsd:element name="AvailableCredit" type="xsd:decimal"/>
    </xsd:sequence></xsd:complexType></xsd:element>
  </xsd:schema></types>
  <message name="CheckCreditInput"><part name="body" element="tns:CheckCreditRequest"/></message>
  <message name="CheckCreditOutput"><part name="body" element="tns:CheckCreditResponse"/></message>
  <portType name="CreditPortType"><operation name="CheckCredit"><input message="tns:CheckCreditInput"/><output message="tns:CheckCreditOutput"/></operation></portType>
  <binding name="CreditBinding" type="tns:CreditPortType"><soap:binding style="document" transport="http://schemas.xmlsoap.org/soap/http"/>
    <operation name="CheckCredit"><soap:operation soapAction="http://pms.local/credit/CheckCredit"/>
      <input><soap:body use="literal"/></input><output><soap:body use="literal"/></output></operation></binding>
  <service name="CreditService"><port name="CreditPort" binding="tns:CreditBinding"><soap:address location="http://` + host + `/soap/credit"/></port></service>
</definitions>`
}
