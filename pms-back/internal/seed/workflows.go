package seed

import "pms/internal/domain"

// Demo is one seeded workflow.
type Demo struct {
	Key, Name, Description string
	Tags                   []string
	Def                    func() *domain.WorkflowVersion
}

// Demos lists every seeded workflow. Each one showcases different features so
// a newcomer can learn the engine by opening them in the builder.
func Demos() []Demo {
	return []Demo{
		{SampleWorkflowKey, "Order Fulfillment (demo)",
			"Inventory (REST) → Credit check (SOAP) → Customer tier (DB) → Decision → Manager approval → Fulfillment (REST) → Notification. Compensation: release inventory.",
			[]string{"demo", "orders"}, SampleDefinition},
		{"credit_limit_review", "Credit Limit Review (demo)",
			"Two SOAP calls (ERP account + credit bureau) → decision → finance approval with 1h timeout → ERP update (REST) → notification.",
			[]string{"demo", "finance", "soap", "approval"}, CreditLimitDefinition},
		{"inventory_restock", "Inventory Restock (demo)",
			"REST GET with path parameter → decision → automatic map (build PO) → 5s delay → supplier call → status. Shows WAITING orders and data reshaping.",
			[]string{"demo", "inventory", "delay"}, RestockDefinition},
		{"resilience_demo", "Resilience & Error Routing (demo)",
			"Flaky REST call with retries/backoff, a failure transition to a fallback, and a DB lookup routed on the 'empty' outcome.",
			[]string{"demo", "retries", "errors"}, ResilienceDefinition},
		{"guarded_payment", "Guarded Payment (demo)",
			"Payment capture that must never run twice: the stage is not retryable and not skippable. A receipt stage stays skippable. Set simulate_status=503 to see it fail and stay locked.",
			[]string{"demo", "operator-controls"}, GuardedPaymentDefinition},
		{"list_building", "List Building (demo)",
			"REST list + DB rows → $map with $where/$to (filter, pick and rename fields, loop.number) → nested lists in a JSON body → XML body via {{#each}} → list filters (pluck, unique, sum, where) in status metadata.",
			[]string{"demo", "mapping", "lists"}, ListBuildingDefinition},
	}
}

func tr(from, to, trig, label string) domain.Transition {
	return domain.Transition{FromStageKey: from, ToStageKey: to, Trigger: trig, Label: label}
}

func fill(stages []domain.Stage) []domain.Stage {
	for i := range stages {
		if stages[i].Inputs == nil {
			stages[i].Inputs = []domain.Mapping{}
		}
		if stages[i].Outputs == nil {
			stages[i].Outputs = []domain.Mapping{}
		}
	}
	return stages
}

var apiKeyAuth = kv{"type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}", "in": "header"}

func pos(x, y float64) domain.Position { return domain.Position{X: x, Y: y} }

// ---------------------------------------------------------------- credit limit

func CreditLimitDefinition() *domain.WorkflowVersion {
	soapRetry := domain.RetryPolicy{MaxRetries: 2, BackoffMS: 1000, BackoffMultiplier: 2, MaxBackoffMS: 8000}
	stages := []domain.Stage{
		{
			Key: "erp_account", Name: "ERP Account (SOAP)", Type: domain.StageSOAP, Position: pos(0, 160), RetryPolicy: soapRetry, TimeoutMS: 10000,
			Description: "GetCustomerAccount on the mock ERP. XML attributes become @id, values are typed.",
			Config: j(kv{
				"endpoint": "{{vars.MOCK_SOAP_URL}}/soap/erp", "soap_action": "GetCustomerAccount", "version": "1.1",
				"envelope": `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
  <soapenv:Body>
    <cr:GetCustomerAccountRequest><cr:CustomerId>{{order.customer.id}}</cr:CustomerId></cr:GetCustomerAccountRequest>
  </soapenv:Body>
</soapenv:Envelope>`,
			}),
			Outputs: []domain.Mapping{
				outDef("account_status", "$.GetCustomerAccountResponse.Account.Status", `"UNKNOWN"`),
				outDef("current_limit", "$.GetCustomerAccountResponse.Account.CreditLimit", `0`),
				outDef("balance", "$.GetCustomerAccountResponse.Account.OutstandingBalance", `0`),
				outDef("payment_terms", "$.GetCustomerAccountResponse.Account.PaymentTerms", `""`),
			},
		},
		{
			Key: "bureau_score", Name: "Credit Bureau (SOAP)", Type: domain.StageSOAP, Position: pos(300, 160), RetryPolicy: soapRetry, TimeoutMS: 10000,
			Config: j(kv{
				"endpoint": "{{vars.MOCK_SOAP_URL}}/soap/credit", "soap_action": "CheckCredit", "version": "1.1",
				"envelope": `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
  <soapenv:Body>
    <cr:CheckCreditRequest>
      <cr:CustomerId>{{order.customer.id}}</cr:CustomerId>
      <cr:CustomerName>{{order.customer.name}}</cr:CustomerName>
      <cr:Amount>{{order.requested_limit}}</cr:Amount>
      <cr:Currency>USD</cr:Currency>
    </cr:CheckCreditRequest>
  </soapenv:Body>
</soapenv:Envelope>`,
			}),
			Outputs: []domain.Mapping{
				out("score", "$.CheckCreditResponse.CreditScore"),
				out("risk", "$.CheckCreditResponse.RiskLevel"),
			},
		},
		{
			Key: "evaluate", Name: "Evaluate Request", Type: domain.StageDecision, Position: pos(600, 160),
			Config: j(kv{"default_branch": "finance_review", "branches": []kv{
				{"name": "deny", "label": "Inactive account or poor score", "condition": kv{"type": "group", "logic": "OR", "conditions": []kv{
					{"type": "rule", "left": "steps.erp_account.output.account_status", "operator": "neq", "right": "ACTIVE"},
					{"type": "rule", "left": "steps.bureau_score.output.score", "operator": "lt", "right": "600"},
				}}},
				{"name": "auto_increase", "label": "Excellent score, small request", "condition": kv{"type": "group", "logic": "AND", "conditions": []kv{
					{"type": "rule", "left": "steps.bureau_score.output.score", "operator": "gte", "right": "750"},
					{"type": "rule", "left": "order.requested_limit", "operator": "lte", "right": "25000"},
				}}},
			}}),
		},
		{
			Key: "finance_review", Name: "Finance Review", Type: domain.StageApproval, Position: pos(900, 300),
			Config: j(kv{
				"title":           "Credit limit {{order.requested_limit}} for {{order.customer.name}}",
				"instructions":    "Customer asks to raise the limit from {{steps.erp_account.output.current_limit}} to {{order.requested_limit}}.\nReason: {{order.reason}}",
				"approver_roles":  []string{"approver"},
				"require_comment": false, "timeout_seconds": 3600, "timeout_action": "reject",
				"display_fields": []kv{
					pair("Customer", "{{order.customer.name}} ({{order.customer.id}})"),
					pair("Current limit", "steps.erp_account.output.current_limit"),
					pair("Requested limit", "order.requested_limit"),
					pair("Outstanding balance", "steps.erp_account.output.balance"),
					pair("Bureau score", "{{steps.bureau_score.output.score}} ({{steps.bureau_score.output.risk}})"),
				},
			}),
			Outputs: []domain.Mapping{out("approved_by", "$.decided_by"), out("comment", "$.comment")},
		},
		{
			Key: "update_erp", Name: "Update ERP Limit (REST)", Type: domain.StageREST, Position: pos(1200, 160),
			Description: "Simulated ERP update via the echo endpoint; body built with a KV mapping",
			Config: j(kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/echo", "body_mode": "mapping",
				"headers": []kv{pair("X-Correlation-Id", "{{meta.reference}}")},
				"body_mapping": []kv{
					pair("customer_id", "order.customer.id"),
					pair("limit.old", "steps.erp_account.output.current_limit"),
					pair("limit.new", "order.requested_limit"),
					pair("approved_by", "{{steps.finance_review.output.approved_by | default:\"auto\"}}"),
				},
			}),
			Outputs: []domain.Mapping{out("new_limit", "$.body.limit.new")},
		},
		{
			Key: "notify", Name: "Notify Account Manager", Type: domain.StageAutomatic, Position: pos(1500, 160),
			Config: j(kv{"action": "webhook", "webhook": kv{
				"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/notifications", "auth": apiKeyAuth, "body_mode": "json",
				"body": `{"channel":"email","to":"{{order.customer.id}}@accounts.test","template":"limit_changed","data":{"new_limit":"{{steps.update_erp.output.new_limit}}"}}`,
			}}),
		},
		{
			Key: "limit_raised", Name: "Limit Raised", Type: domain.StageAutomatic, Position: pos(1800, 160),
			Config: j(kv{"action": "set_status", "business_status": "LIMIT_RAISED", "metadata": []kv{pair("new_limit", "steps.update_erp.output.new_limit")}}),
		},
		{
			Key: "limit_denied", Name: "Limit Denied", Type: domain.StageAutomatic, Position: pos(1200, 460),
			Config: j(kv{"action": "set_status", "business_status": "LIMIT_DENIED", "metadata": []kv{
				pair("reason", "{{steps.finance_review.output.comment | default:\"automatic denial\"}}"),
			}}),
		},
	}
	return &domain.WorkflowVersion{
		StartStageKey: "erp_account",
		Changelog:     "Seeded demo workflow",
		Settings: domain.VersionSettings{
			SamplePayload:  j(kv{"request_id": "CLR-1", "customer": kv{"id": "CUST-002", "name": "Globex"}, "requested_limit": 40000, "reason": "seasonal volume"}),
			RequiredFields: []string{"customer.id", "requested_limit"},
		},
		Stages: fill(stages),
		Transitions: []domain.Transition{
			tr("erp_account", "bureau_score", "success", ""),
			tr("bureau_score", "evaluate", "success", ""),
			tr("evaluate", "limit_denied", "deny", "deny"),
			tr("evaluate", "update_erp", "auto_increase", "auto"),
			tr("evaluate", "finance_review", "finance_review", "review"),
			tr("finance_review", "update_erp", "approved", "approved"),
			tr("finance_review", "limit_denied", "rejected", "rejected"),
			tr("finance_review", "limit_denied", "timeout", "timeout"),
			tr("update_erp", "notify", "success", ""),
			tr("notify", "limit_raised", "*", ""),
		},
	}
}

// ---------------------------------------------------------------- restock

func RestockDefinition() *domain.WorkflowVersion {
	stages := []domain.Stage{
		{
			Key: "stock_level", Name: "Get Stock Level (REST GET)", Type: domain.StageREST, Position: pos(0, 160),
			RetryPolicy: domain.RetryPolicy{MaxRetries: 3, BackoffMS: 500, BackoffMultiplier: 2},
			Config:      j(kv{"method": "GET", "url": "{{vars.MOCK_REST_URL}}/api/inventory/{{order.sku | urlencode}}", "auth": apiKeyAuth}),
			Outputs: []domain.Mapping{
				out("available", "$.data.available"),
				out("product", "$.data.name"),
				out("warehouse", "$.data.warehouse"),
			},
		},
		{
			Key: "needs_restock", Name: "Below Minimum?", Type: domain.StageDecision, Position: pos(300, 160),
			Config: j(kv{"default_branch": "stock_ok", "branches": []kv{
				{"name": "restock", "label": "available < min_level", "condition": kv{"type": "group", "logic": "AND", "conditions": []kv{
					{"type": "rule", "left": "steps.stock_level.output.available", "operator": "lt", "right": "order.min_level", "right_type": "path"},
				}}},
			}}),
		},
		{
			Key: "build_po", Name: "Build Purchase Order (map)", Type: domain.StageAutomatic, Position: pos(600, 60),
			Description: "Reshapes data into a purchase order object: steps.build_po.output.*",
			Config: j(kv{"action": "map", "mappings": []kv{
				pair("po_number", "PO-{{meta.reference}}"),
				pair("sku", "order.sku"),
				pair("product", "steps.stock_level.output.product"),
				pair("quantity", "{{order.reorder_qty | default:100}}"),
				pair("ship_to", "steps.stock_level.output.warehouse"),
				pair("requested_by", "order.requested_by"),
			}}),
		},
		{
			Key: "supplier_wait", Name: "Wait for Supplier Window (5s)", Type: domain.StageAutomatic, Position: pos(900, 60),
			Description: "Delay action: the order shows WAITING, then resumes via a RabbitMQ delay queue",
			Config:      j(kv{"action": "delay", "delay_seconds": "{{order.wait_seconds | default:5}}"}),
		},
		{
			Key: "send_po", Name: "Send PO to Supplier (REST)", Type: domain.StageREST, Position: pos(1200, 60),
			Config:  j(kv{"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/echo", "body_mode": "json", "body": `{"purchase_order": "{{steps.build_po.output}}"}`}),
			Outputs: []domain.Mapping{out("po_number", "$.body.purchase_order.po_number"), out("quantity", "$.body.purchase_order.quantity")},
		},
		{
			Key: "log_po", Name: "Audit Log", Type: domain.StageAutomatic, Position: pos(1500, 60),
			Config: j(kv{"action": "log", "message": "PO {{steps.send_po.output.po_number}} sent for {{steps.send_po.output.quantity}} × {{order.sku}}"}),
		},
		{
			Key: "restock_ordered", Name: "Restock Ordered", Type: domain.StageAutomatic, Position: pos(1800, 60),
			Config: j(kv{"action": "set_status", "business_status": "RESTOCK_ORDERED", "metadata": []kv{pair("po_number", "steps.send_po.output.po_number")}}),
		},
		{
			Key: "stock_ok", Name: "Stock OK", Type: domain.StageAutomatic, Position: pos(600, 300),
			Config: j(kv{"action": "set_status", "business_status": "STOCK_OK", "metadata": []kv{pair("available", "steps.stock_level.output.available")}}),
		},
	}
	return &domain.WorkflowVersion{
		StartStageKey: "stock_level",
		Changelog:     "Seeded demo workflow",
		Settings: domain.VersionSettings{
			SamplePayload:  j(kv{"sku": "SKU-200", "min_level": 50, "reorder_qty": 200, "requested_by": "planner@demo.test"}),
			RequiredFields: []string{"sku", "min_level"},
		},
		Stages: fill(stages),
		Transitions: []domain.Transition{
			tr("stock_level", "needs_restock", "success", ""),
			tr("needs_restock", "build_po", "restock", "restock"),
			tr("needs_restock", "stock_ok", "stock_ok", "ok"),
			tr("build_po", "supplier_wait", "success", ""),
			tr("supplier_wait", "send_po", "success", ""),
			tr("send_po", "log_po", "success", ""),
			tr("log_po", "restock_ordered", "*", ""),
		},
	}
}

// ---------------------------------------------------------------- resilience

func ResilienceDefinition() *domain.WorkflowVersion {
	stages := []domain.Stage{
		{
			Key: "lookup_customer", Name: "Lookup Customer (DB)", Type: domain.StageDatabase, Position: pos(0, 160),
			Description: "No row → outcome 'empty' (routed to a log stage instead of failing)",
			Config: j(kv{"connection": "mock_lookup", "mode": "query",
				"sql": "SELECT customer_id, name, region FROM customers WHERE customer_id = {{order.customer_id}}"}),
			Outputs: []domain.Mapping{outDef("region", "$.first.region", `"UNKNOWN"`)},
		},
		{
			Key: "unknown_customer", Name: "Log Unknown Customer", Type: domain.StageAutomatic, Position: pos(300, 360),
			Config: j(kv{"action": "log", "message": "customer {{order.customer_id}} not found; continuing as guest"}),
		},
		{
			Key: "flaky_call", Name: "Flaky Upstream (REST, retries)", Type: domain.StageREST, Position: pos(600, 160),
			Description: "fail_rate in the payload makes the mock return 503 randomly; the stage retries with exponential backoff",
			RetryPolicy: domain.RetryPolicy{MaxRetries: 4, BackoffMS: 500, BackoffMultiplier: 2, MaxBackoffMS: 4000},
			TimeoutMS:   5000,
			Config: j(kv{"method": "GET", "auth": apiKeyAuth,
				"url":   "{{vars.MOCK_REST_URL}}/api/inventory/SKU-100",
				"query": []kv{pair("fail_rate", "{{order.fail_rate | default:0.5}}")}}),
			Outputs: []domain.Mapping{out("available", "$.data.available")},
		},
		{
			Key: "fallback", Name: "Fallback (cached answer)", Type: domain.StageAutomatic, Position: pos(900, 360),
			Description: "Reached through the 'failure' transition after retries are exhausted",
			Config:      j(kv{"action": "map", "mappings": []kv{pair("available", "0"), pair("source", "fallback"), pair("last_error", "steps.flaky_call.error")}}),
		},
		{
			Key: "healthy", Name: "Upstream OK", Type: domain.StageAutomatic, Position: pos(900, 60),
			Config: j(kv{"action": "set_status", "business_status": "UPSTREAM_OK", "metadata": []kv{
				pair("attempts", "steps.flaky_call.attempt"), pair("region", "steps.lookup_customer.output.region")}}),
		},
		{
			Key: "degraded", Name: "Degraded", Type: domain.StageAutomatic, Position: pos(1200, 360),
			Config: j(kv{"action": "set_status", "business_status": "DEGRADED", "metadata": []kv{pair("error", "steps.flaky_call.error")}}),
		},
	}
	return &domain.WorkflowVersion{
		StartStageKey: "lookup_customer",
		Changelog:     "Seeded demo workflow",
		Settings: domain.VersionSettings{
			SamplePayload: j(kv{"customer_id": "CUST-001", "fail_rate": 0.5}),
		},
		Stages: fill(stages),
		Transitions: []domain.Transition{
			tr("lookup_customer", "flaky_call", "success", ""),
			tr("lookup_customer", "unknown_customer", "empty", "not found"),
			tr("unknown_customer", "flaky_call", "*", ""),
			tr("flaky_call", "healthy", "success", ""),
			tr("flaky_call", "fallback", "failure", "after retries"),
			tr("fallback", "degraded", "*", ""),
		},
	}
}

// ------------------------------------------------------------ guarded payment

// GuardedPaymentDefinition shows the per-stage operator flags: capture_payment
// is retryable=false (no automatic retries even for a 503, and no manual
// retry/resume) and skippable=false; send_receipt may be skipped.
func GuardedPaymentDefinition() *domain.WorkflowVersion {
	stages := []domain.Stage{
		{
			Key: "capture_payment", Name: "Capture Payment (no retry, no skip)", Type: domain.StageREST, Position: pos(0, 160),
			Description: "Not idempotent at the provider: a second capture would charge twice. simulate_status picks the mock's answer.",
			Retryable:   domain.BoolPtr(false), Skippable: domain.BoolPtr(false), TimeoutMS: 5000,
			Config: j(kv{"method": "POST", "auth": apiKeyAuth, "body_mode": "json",
				"url":  "{{vars.MOCK_REST_URL}}/api/status/{{order.simulate_status | default:200}}",
				"body": `{"amount": {{order.amount}}, "currency": "{{order.currency | default:EUR}}", "order": "{{meta.reference}}", "channel": "{{meta.channel}}"}`}),
			Outputs: []domain.Mapping{out("provider_status", "$.status")},
		},
		{
			Key: "send_receipt", Name: "Send Receipt (skippable)", Type: domain.StageREST, Position: pos(320, 160),
			Description: "Retried twice on transient errors; operators may skip it",
			RetryPolicy: domain.RetryPolicy{MaxRetries: 2, BackoffMS: 300},
			Config: j(kv{"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/notifications", "auth": apiKeyAuth, "body_mode": "json",
				"body": `{"channel":"email","to":"{{order.email | default:buyer@example.com}}","template":"payment_receipt","data":{"reference":"{{meta.reference}}","amount":{{order.amount}},"via":"{{meta.channel}}"}}`}),
			Outputs: []domain.Mapping{out("notification_id", "$.notification_id")},
		},
		{
			Key: "paid", Name: "Paid", Type: domain.StageAutomatic, Position: pos(640, 160),
			Config: j(kv{"action": "set_status", "business_status": "PAID", "metadata": []kv{pair("paid_via", "meta.channel")}}),
		},
	}
	return &domain.WorkflowVersion{
		StartStageKey: "capture_payment",
		Changelog:     "Seeded demo workflow",
		Settings:      domain.VersionSettings{SamplePayload: j(kv{"amount": 120, "currency": "EUR", "simulate_status": 200})},
		Stages:        fill(stages),
		Transitions: []domain.Transition{
			tr("capture_payment", "send_receipt", "success", ""),
			tr("send_receipt", "paid", "success", ""),
		},
	}
}

// ------------------------------------------------------------ list building

// ListBuildingDefinition shows how request bodies are built from lists: a
// REST list response and multi-row DB results are filtered, reshaped
// ($map / $where / $to), nested, aggregated with list filters and rendered
// into XML with {{#each}}.
func ListBuildingDefinition() *domain.WorkflowVersion {
	// Lines with a positive quantity, renumbered 1..n after filtering.
	lines := `{"$map": "order.lines", "$as": "line", "$where": "{{line.qty | int | gt:0}}",
  "$to": {"line_no": "{{loop.number}}", "sku": "{{line.sku}}", "quantity": "{{line.qty | int}}",
          "note": "{{line.note | default:\"-\"}}", "tags": "{{line.tags | default:[]}}"}}`
	// Catalog items under 100 available units, keeping three fields.
	lowStock := `{"$map": "steps.catalog.output.items", "$as": "p", "$where": "{{p.available | lt:100}}",
  "$to": {"sku": "{{p.sku}}", "available": "{{p.available}}", "warehouse": "{{p.warehouse}}"}}`

	quoteBody := `{
  "quote_id": "{{order.quote_id}}",
  "customer_id": "{{order.customer_id}}",
  "lines": "{{steps.shape.output.lines}}",
  "reorder": {"$map": "steps.shape.output.low_stock", "$as": "p",
              "$to": {"sku": "{{p.sku}}", "qty": "{{order.reorder_qty | default:100 | int}}", "ship_to": "{{p.warehouse}}"}},
  "notify": {"$map": "steps.region_customers.response.rows", "$as": "c",
             "$to": {"customer": "{{c.customer_id}}", "name": "{{c.name}}", "manager": "{{c.account_manager}}", "primary": "{{loop.first}}",
                     "items": {"$map": "steps.shape.output.lines", "$as": "l", "$to": {"sku": "{{l.sku}}", "qty": "{{l.quantity}}"}}}},
  "summary": {"skus": "{{steps.shape.output.skus}}", "total_units": "{{steps.shape.output.total_units}}",
              "managers": "{{steps.shape.output.managers}}", "in_stock_skus": "{{steps.shape.output.in_stock_skus}}"}
}`
	xmlBody := `<Quote id="{{order.quote_id | xml}}" customer="{{order.customer_id | xml}}">
{{#each steps.shape.output.lines as l}}  <Line no="{{loop.number}}" of="{{loop.count}}" sku="{{l.sku | xml}}" qty="{{l.quantity}}">{{#each l.tags as t}}<Tag>{{t | xml}}</Tag>{{/each}}</Line>
{{/each}}</Quote>`

	stages := []domain.Stage{
		{
			Key: "catalog", Name: "Catalog (REST list)", Type: domain.StageREST, Position: pos(0, 160),
			Description: "GET /api/inventory returns a list of products: output.items",
			RetryPolicy: domain.RetryPolicy{MaxRetries: 2, BackoffMS: 500, BackoffMultiplier: 2},
			Config:      j(kv{"method": "GET", "url": "{{vars.MOCK_REST_URL}}/api/inventory", "auth": apiKeyAuth}),
			Outputs:     []domain.Mapping{out("items", "$.data")},
		},
		{
			Key: "region_customers", Name: "Customers in Region (DB rows)", Type: domain.StageDatabase, Position: pos(300, 160),
			Description: "Several rows: response.rows. No rows (outcome 'empty') is fine: $map turns nothing into []",
			Config: j(kv{"connection": "mock_lookup", "mode": "query",
				"sql": "SELECT customer_id, name, tier, account_manager FROM customers WHERE active AND region = {{order.region}} ORDER BY customer_id"}),
			Outputs: []domain.Mapping{out("count", "$.row_count")},
		},
		{
			Key: "shape", Name: "Shape Lists (map)", Type: domain.StageAutomatic, Position: pos(600, 160),
			Description: "$map with $where/$to plus list filters (pluck, unique, sum, where, join)",
			Config: j(kv{"action": "map", "mappings": []kv{
				pair("lines", lines),
				pair("low_stock", lowStock),
				pair("skus", `{{order.lines | pluck:sku | unique | join:","}}`),
				pair("total_units", "{{order.lines | pluck:qty | sum}}"),
				pair("managers", "{{steps.region_customers.response.rows | pluck:account_manager | unique}}"),
				pair("in_stock_skus", "{{steps.catalog.output.items | where:available | pluck:sku}}"),
			}}),
		},
		{
			Key: "has_lines", Name: "Anything to Quote?", Type: domain.StageDecision, Position: pos(900, 160),
			Config: j(kv{"default_branch": "empty_quote", "branches": []kv{
				{"name": "quote", "label": "lines not empty", "condition": kv{"type": "group", "logic": "AND", "conditions": []kv{
					{"type": "rule", "left": "steps.shape.output.lines", "operator": "not_empty"},
				}}},
			}}),
		},
		{
			Key: "send_quote", Name: "Send Quote (JSON body with lists)", Type: domain.StageREST, Position: pos(1200, 60),
			Description: "Nested $map: one notify entry per DB row, each with the quote lines",
			Config:      j(kv{"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/echo", "body_mode": "json", "body": quoteBody}),
			Outputs: []domain.Mapping{
				out("lines", "$.body.lines"),
				out("reorder", "$.body.reorder"),
				out("notify", "$.body.notify"),
			},
		},
		{
			Key: "send_xml", Name: "Send Quote (XML via #each)", Type: domain.StageREST, Position: pos(1500, 60),
			Description: "Raw body rendered with nested {{#each}} blocks and the xml filter",
			Config: j(kv{"method": "POST", "url": "{{vars.MOCK_REST_URL}}/api/echo", "body_mode": "raw",
				"content_type": "application/xml", "body": xmlBody}),
			Outputs: []domain.Mapping{out("xml", "$.body")},
		},
		{
			Key: "summary_log", Name: "Summary (text #each)", Type: domain.StageAutomatic, Position: pos(1800, 60),
			Config: j(kv{"action": "log", "message": `Quote {{order.quote_id}}: {{#each steps.shape.output.lines as l sep=", "}}{{l.quantity}} x {{l.sku}}{{/each}}; reorder: {{steps.shape.output.low_stock | pluck:sku | join:"/" | default:"none"}}`}),
		},
		{
			Key: "quoted", Name: "Quoted", Type: domain.StageAutomatic, Position: pos(2100, 60),
			Config: j(kv{"action": "set_status", "business_status": "QUOTED", "metadata": []kv{
				pair("line_count", "{{steps.send_quote.output.lines | length}}"),
				pair("total_units", "steps.shape.output.total_units"),
				pair("reorder_skus", "{{steps.send_quote.output.reorder | pluck:sku}}"),
				pair("notified", "{{steps.send_quote.output.notify | pluck:customer}}"),
			}}),
		},
		{
			Key: "empty_quote", Name: "Nothing to Quote", Type: domain.StageAutomatic, Position: pos(1200, 320),
			Config: j(kv{"action": "set_status", "business_status": "EMPTY_QUOTE", "metadata": []kv{
				pair("skipped_skus", `{{order.lines | pluck:sku | join:","}}`),
			}}),
		},
	}
	return &domain.WorkflowVersion{
		StartStageKey: "catalog",
		Changelog:     "Seeded demo workflow",
		Settings: domain.VersionSettings{
			SamplePayload: j(kv{"quote_id": "Q-1001", "customer_id": "CUST-001", "region": "NA", "reorder_qty": 250,
				"lines": []kv{
					{"sku": "SKU-100", "qty": "3", "note": "rush"},
					{"sku": "SKU-300", "qty": "0"},
					{"sku": "SKU-400", "qty": "12", "tags": []string{"bulk", "pallet"}},
				}}),
			RequiredFields: []string{"quote_id", "lines"},
		},
		Stages: fill(stages),
		Transitions: []domain.Transition{
			tr("catalog", "region_customers", "success", ""),
			tr("region_customers", "shape", "success", ""),
			tr("region_customers", "shape", "empty", "no customers"),
			tr("shape", "has_lines", "success", ""),
			tr("has_lines", "send_quote", "quote", "lines"),
			tr("has_lines", "empty_quote", "empty_quote", "none"),
			tr("send_quote", "send_xml", "success", ""),
			tr("send_xml", "summary_log", "success", ""),
			tr("summary_log", "quoted", "*", ""),
		},
	}
}
