// Package seed installs demo data: global variables, the mock lookup
// database connection (+ its schema) and a published end-to-end sample
// workflow wired to the Dockerized mock REST / SOAP / DB services.
// It is idempotent and runs on startup when SEED_DEMO=true, or on demand via
// POST /api/v1/admin/seed (what `go run ./cmd/fixtures seed` calls).
package seed

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"pms/internal/config"
	"pms/internal/domain"
	"pms/internal/store"
)

//go:embed mock_lookup.sql
var mockLookupSQL string

const SampleWorkflowKey = "order_fulfillment"

func Run(ctx context.Context, s *store.Store, cfg config.Config) error {
	// 1. mock lookup schema (demo "external" database)
	if _, err := s.Pool.Exec(ctx, mockLookupSQL); err != nil {
		zap.L().Warn("could not create mock_lookup schema (database stage demo will fail)", zap.Error(err))
	}

	// 1b. demo order channels (created when missing; UI edits survive)
	for _, c := range DemoChannels() {
		if err := s.EnsureChannel(ctx, &c); err != nil {
			return fmt.Errorf("seed channel %s: %w", c.Key, err)
		}
	}

	// 2. global variables (only created when missing so UI edits survive restarts)
	vars := []domain.Variable{
		{Key: "MOCK_REST_URL", Value: cfg.MockRESTURL, Description: "Base URL of the mock REST service"},
		{Key: "MOCK_SOAP_URL", Value: cfg.MockSOAPURL, Description: "Base URL of the mock SOAP service"},
		{Key: "MOCK_API_KEY", Value: "demo-key-123", IsSecret: true, Description: "API key expected by the mock REST service"},
	}
	existing, err := s.VariablesMap(ctx)
	if err != nil {
		return err
	}
	for _, v := range vars {
		if _, ok := existing[v.Key]; ok {
			continue
		}
		v := v
		if _, err := s.UpsertVariable(ctx, &v); err != nil {
			return err
		}
	}

	// 3. connection to the mock lookup DB
	if _, err := s.GetConnection(ctx, "mock_lookup"); errors.Is(err, store.ErrNotFound) {
		dsn := cfg.MockLookupDSN
		if dsn == "" {
			dsn = withSearchPath(cfg.DatabaseURL, "mock_lookup")
		}
		if _, err := s.UpsertConnection(ctx, &domain.Connection{Name: "mock_lookup", Driver: "postgres", DSN: dsn, ReadOnly: true,
			Description: "Mock customer lookup database (schema mock_lookup)"}); err != nil {
			return err
		}
	}

	// 4. demo workflows (each created + published once; later UI edits are kept)
	for _, d := range Demos() {
		if err := ensureWorkflow(ctx, s, d); err != nil {
			return fmt.Errorf("seed workflow %s: %w", d.Key, err)
		}
	}
	return nil
}

func ensureWorkflow(ctx context.Context, s *store.Store, d Demo) error {
	if _, err := s.GetWorkflow(ctx, d.Key); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	w, err := s.CreateWorkflow(ctx, &domain.Workflow{Key: d.Key, Name: d.Name, Description: d.Description, Tags: d.Tags, CreatedBy: "seed"})
	if err != nil {
		return err
	}
	v, err := s.CreateVersion(ctx, w.ID, "", "seed")
	if err != nil {
		return err
	}
	if _, err := s.SaveDefinition(ctx, v.ID, d.Def()); err != nil {
		return err
	}
	if err := s.PublishVersion(ctx, v.ID, "seed"); err != nil {
		return err
	}
	zap.L().Info("seeded demo workflow", zap.String("key", d.Key))
	return nil
}

func withSearchPath(dsn, schema string) string {
	if strings.Contains(dsn, "://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "search_path=" + schema
	}
	return dsn + " search_path=" + schema
}

func j(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("seed marshal: %v", err))
	}
	return b
}

type kv = map[string]any

func pair(k, v string) kv { return kv{"key": k, "value": v} }

func out(name, expr string) domain.Mapping { return domain.Mapping{Name: name, Expression: expr} }

func outDef(name, expr, def string) domain.Mapping {
	return domain.Mapping{Name: name, Expression: expr, DefaultValue: json.RawMessage(def)}
}

// SampleDefinition is the demo graph. Exported for tests.
func SampleDefinition() *domain.WorkflowVersion {
	sample := kv{
		"order_id": "SO-1001",
		"customer": kv{"id": "CUST-001", "name": "Acme Corp", "email": "buyer@acme.test"},
		"items": []kv{
			{"sku": "SKU-100", "quantity": 2, "unit_price": 49.5},
		},
		"total_amount": 99,
		"currency":     "USD",
		"shipping":     kv{"address": "1 Main St", "city": "Springfield", "country": "US"},
	}
	retry := domain.RetryPolicy{MaxRetries: 3, BackoffMS: 1000, BackoffMultiplier: 2, MaxBackoffMS: 10000}

	stages := []domain.Stage{
		{
			Key: "order_received", Name: "Order Received", Type: domain.StageAutomatic,
			Description: "Normalizes the incoming payload into reusable fields",
			Position:    domain.Position{X: 0, Y: 160},
			Config: j(kv{"action": "map", "mappings": []kv{
				pair("customer_id", "order.customer.id"),
				pair("total", "order.total_amount"),
				pair("item_count", "{{order.items | length}}"),
				pair("primary_sku", "order.items[0].sku"),
				pair("received_at", "{{fn.now}}"),
			}}),
		},
		{
			Key: "check_inventory", Name: "Check Inventory", Type: domain.StageREST,
			Description: "Mock REST: reserve stock for every line item",
			Position:    domain.Position{X: 300, Y: 160}, RetryPolicy: retry, TimeoutMS: 10000,
			Config: j(kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/inventory/check",
				"headers":   []kv{pair("X-Correlation-Id", "{{meta.reference}}")},
				"auth":      kv{"type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}", "in": "header"},
				"body_mode": "json",
				"body": `{
  "order_id": "{{order.order_id}}",
  "warehouse_region": "{{order.shipping.country}}",
  "items": "{{order.items}}"
}`,
			}),
			Outputs: []domain.Mapping{
				out("available", "$.available"),
				out("reservation_id", "$.reservation_id"),
				out("warehouse", "$.warehouse"),
				out("unavailable_skus", "$.items[?(@.in_stock == false)].sku"),
			},
		},
		{
			Key: "credit_check", Name: "Credit Check", Type: domain.StageSOAP,
			Description: "Mock SOAP: legacy credit bureau, response auto-converted to JSON",
			Position:    domain.Position{X: 600, Y: 160}, RetryPolicy: retry, TimeoutMS: 10000,
			Config: j(kv{
				"endpoint": "{{vars.MOCK_SOAP_URL}}/soap/credit", "soap_action": "http://pms.local/credit/CheckCredit", "version": "1.1",
				"envelope": `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
  <soapenv:Header/>
  <soapenv:Body>
    <cr:CheckCreditRequest>
      <cr:CustomerId>{{order.customer.id}}</cr:CustomerId>
      <cr:CustomerName>{{order.customer.name}}</cr:CustomerName>
      <cr:Amount>{{order.total_amount}}</cr:Amount>
      <cr:Currency>{{order.currency}}</cr:Currency>
    </cr:CheckCreditRequest>
  </soapenv:Body>
</soapenv:Envelope>`,
			}),
			Outputs: []domain.Mapping{
				out("credit_score", "$.CheckCreditResponse.CreditScore"),
				out("risk_level", "$.CheckCreditResponse.RiskLevel"),
				out("credit_approved", "$.CheckCreditResponse.Approved"),
				out("credit_limit", "$.CheckCreditResponse.CreditLimit"),
				out("credit_ref", "$.CheckCreditResponse.ReferenceId"),
			},
		},
		{
			Key: "customer_tier", Name: "Lookup Customer Tier", Type: domain.StageDatabase,
			Description: "Mock DB table: placeholders become bound SQL parameters",
			Position:    domain.Position{X: 900, Y: 160},
			Config: j(kv{
				"connection": "mock_lookup", "mode": "query",
				"sql": "SELECT customer_id, name, tier, discount_pct, max_auto_approve_amount, account_manager\nFROM customers\nWHERE customer_id = {{order.customer.id}} AND active",
			}),
			Outputs: []domain.Mapping{
				outDef("tier", "$.first.tier", `"STANDARD"`),
				outDef("discount_pct", "$.first.discount_pct", `0`),
				outDef("auto_approve_limit", "$.first.max_auto_approve_amount", `0`),
				outDef("account_manager", "$.first.account_manager", `""`),
			},
		},
		{
			Key: "risk_decision", Name: "Risk Decision", Type: domain.StageDecision,
			Description: "Routes using outputs mapped from inventory, credit and tier stages",
			Position:    domain.Position{X: 1200, Y: 160},
			Config: j(kv{
				"default_branch": "manual_review",
				"branches": []kv{
					{"name": "reject", "label": "Out of stock or bad credit", "condition": kv{"type": "group", "logic": "OR", "conditions": []kv{
						{"type": "rule", "left": "steps.check_inventory.output.available", "operator": "is_false"},
						{"type": "rule", "left": "steps.credit_check.output.credit_score", "operator": "lt", "right": "500"},
						{"type": "rule", "left": "steps.credit_check.output.credit_approved", "operator": "eq", "right": "false"},
					}}},
					{"name": "auto_approve", "label": "Trusted customer within limit", "condition": kv{"type": "group", "logic": "AND", "conditions": []kv{
						{"type": "rule", "left": "steps.customer_tier.output.tier", "operator": "in", "right": "GOLD,PLATINUM"},
						{"type": "rule", "left": "steps.credit_check.output.credit_score", "operator": "gte", "right": "700"},
						{"type": "rule", "left": "order.total_amount", "operator": "lte", "right": "steps.customer_tier.output.auto_approve_limit", "right_type": "path"},
					}}},
				},
			}),
		},
		{
			Key: "manager_approval", Name: "Manager Approval", Type: domain.StageApproval,
			Description: "Human-in-the-loop with a summary mapped from previous stages",
			Position:    domain.Position{X: 1500, Y: 300},
			Config: j(kv{
				"title":          "Approve order {{order.order_id}} for {{order.customer.name}}",
				"instructions":   "Customer tier {{steps.customer_tier.output.tier}} with credit score {{steps.credit_check.output.credit_score}} ({{steps.credit_check.output.risk_level}} risk). Amount exceeds the auto-approve limit of {{steps.customer_tier.output.auto_approve_limit}}.",
				"approver_roles": []string{"approver"},
				"display_fields": []kv{
					pair("Customer", "{{order.customer.name}} ({{order.customer.id}})"),
					pair("Amount", "{{order.total_amount}} {{order.currency}}"),
					pair("Credit score", "steps.credit_check.output.credit_score"),
					pair("Risk level", "steps.credit_check.output.risk_level"),
					pair("Customer tier", "steps.customer_tier.output.tier"),
					pair("Account manager", "steps.customer_tier.output.account_manager"),
					pair("Reservation", "steps.check_inventory.output.reservation_id"),
					pair("Warehouse", "steps.check_inventory.output.warehouse"),
				},
				"require_comment": false, "timeout_seconds": 86400, "timeout_action": "reject",
			}),
			Outputs: []domain.Mapping{out("approved_by", "$.decided_by"), out("comment", "$.comment")},
		},
		{
			Key: "fulfill_order", Name: "Fulfill Order", Type: domain.StageREST,
			Description: "Mock REST: uses outputs from inventory, credit, tier and approval",
			Position:    domain.Position{X: 1800, Y: 160}, RetryPolicy: retry, TimeoutMS: 10000,
			Config: j(kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/fulfillment",
				"auth":      kv{"type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}", "in": "header"},
				"headers":   []kv{pair("Idempotency-Key", "{{meta.order_id}}")},
				"body_mode": "mapping",
				"body_mapping": []kv{
					pair("order_id", "order.order_id"),
					pair("reservation_id", "steps.check_inventory.output.reservation_id"),
					pair("warehouse", "steps.check_inventory.output.warehouse"),
					pair("credit.reference", "steps.credit_check.output.credit_ref"),
					pair("credit.score", "steps.credit_check.output.credit_score"),
					pair("customer.id", "order.customer.id"),
					pair("customer.tier", "steps.customer_tier.output.tier"),
					pair("customer.discount_pct", "steps.customer_tier.output.discount_pct"),
					pair("approval.approved_by", "{{steps.manager_approval.output.approved_by | default:\"auto-approved\"}}"),
					pair("approval.comment", "{{steps.manager_approval.output.comment | default:\"\"}}"),
					pair("items", "order.items"),
					pair("ship_to", "order.shipping"),
				},
			}),
			Outputs: []domain.Mapping{
				out("fulfillment_id", "$.fulfillment_id"),
				out("tracking_number", "$.tracking_number"),
				out("carrier", "$.carrier"),
				out("eta", "$.estimated_delivery"),
			},
		},
		{
			Key: "notify_customer", Name: "Notify Customer", Type: domain.StageAutomatic,
			Description: "Webhook to the mock notification endpoint",
			Position:    domain.Position{X: 2100, Y: 160}, RetryPolicy: domain.RetryPolicy{MaxRetries: 2, BackoffMS: 500},
			Config: j(kv{"action": "webhook", "webhook": kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/notifications", "body_mode": "json",
				"auth": kv{"type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}"},
				"body": `{"channel":"email","to":"{{order.customer.email}}","template":"order_shipped","data":{"order_id":"{{order.order_id}}","tracking_number":"{{steps.fulfill_order.output.tracking_number}}","carrier":"{{steps.fulfill_order.output.carrier}}","eta":"{{steps.fulfill_order.output.eta}}"}}`,
			}}),
			Outputs: []domain.Mapping{out("notification_id", "$.notification_id")},
		},
		{
			Key: "mark_fulfilled", Name: "Mark Fulfilled", Type: domain.StageAutomatic,
			Position: domain.Position{X: 2400, Y: 160},
			Config: j(kv{"action": "set_status", "business_status": "FULFILLED", "metadata": []kv{
				pair("tracking_number", "steps.fulfill_order.output.tracking_number"),
				pair("fulfillment_id", "steps.fulfill_order.output.fulfillment_id"),
			}}),
		},
		{
			Key: "order_rejected", Name: "Order Rejected", Type: domain.StageAutomatic,
			Position: domain.Position{X: 1800, Y: 460},
			Config: j(kv{"action": "set_status", "business_status": "REJECTED", "metadata": []kv{
				pair("rejection_reason", "{{steps.manager_approval.output.comment | default:\"automatic risk rejection\"}}"),
			}}),
		},
		{
			Key: "release_inventory", Name: "Release Inventory (compensation)", Type: domain.StageREST,
			Description: "Runs when an order is cancelled with compensate=true",
			Position:    domain.Position{X: 2100, Y: 460},
			Config: j(kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/inventory/release",
				"auth":      kv{"type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}"},
				"body_mode": "json", "body": `{"reservation_id": "{{steps.check_inventory.output.reservation_id}}", "reason": "order cancelled"}`,
				"success_codes": "2xx,404",
			}),
		},
	}
	for i := range stages {
		if stages[i].Inputs == nil {
			stages[i].Inputs = []domain.Mapping{}
		}
		if stages[i].Outputs == nil {
			stages[i].Outputs = []domain.Mapping{}
		}
	}
	tr := func(from, to, trig, label string) domain.Transition {
		return domain.Transition{FromStageKey: from, ToStageKey: to, Trigger: trig, Label: label}
	}
	return &domain.WorkflowVersion{
		StartStageKey: "order_received",
		Changelog:     "Seeded demo workflow",
		Settings: domain.VersionSettings{
			SamplePayload:        j(sample),
			CompensationStageKey: "release_inventory",
			RequiredFields:       []string{"order_id", "customer.id", "items"},
			MaxSteps:             100,
		},
		Stages: stages,
		Transitions: []domain.Transition{
			tr("order_received", "check_inventory", "success", ""),
			tr("check_inventory", "credit_check", "success", ""),
			tr("credit_check", "customer_tier", "success", ""),
			tr("customer_tier", "risk_decision", "*", ""),
			tr("risk_decision", "order_rejected", "reject", "reject"),
			tr("risk_decision", "fulfill_order", "auto_approve", "auto approve"),
			tr("risk_decision", "manager_approval", "manual_review", "manual review"),
			tr("manager_approval", "fulfill_order", "approved", "approved"),
			tr("manager_approval", "order_rejected", "rejected", "rejected"),
			tr("fulfill_order", "notify_customer", "success", ""),
			tr("notify_customer", "mark_fulfilled", "*", ""),
		},
	}
}

// DemoChannels are the sample order sources. "api" and "web" come from the
// migration; these show per-channel restrictions.
func DemoChannels() []domain.Channel {
	return []domain.Channel{
		{Key: "mobile", Name: "Mobile app", Description: "iOS / Android storefront", Enabled: true},
		{Key: "partner", Name: "Partner API", Description: "B2B partners; may only place orders and credit reviews",
			Enabled: true, AllowedWorkflows: []string{"order_fulfillment", "credit_limit_review"}},
		{Key: "batch", Name: "Batch import", Description: "Nightly file imports (restocking only)",
			Enabled: true, AllowedWorkflows: []string{"inventory_restock"}},
		{Key: "legacy_pos", Name: "Legacy POS", Description: "Retired point-of-sale integration (disabled)", Enabled: false},
	}
}
