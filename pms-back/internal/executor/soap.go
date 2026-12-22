package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"pms/internal/domain"
	"pms/internal/mapping"
	"pms/internal/xmljson"
)

type SOAPConfig struct {
	Endpoint   string       `json:"endpoint"`
	SOAPAction string       `json:"soap_action"`
	Version    string       `json:"version"` // "1.1" (default) | "1.2"
	Headers    []mapping.KV `json:"headers"`
	Auth       HTTPAuth     `json:"auth"`
	// Full envelope template. Placeholders are XML-escaped automatically.
	Envelope string `json:"envelope"`
	// When true the whole converted document is exposed instead of Envelope.Body.
	KeepEnvelope       bool `json:"keep_envelope"`
	InsecureSkipVerify bool `json:"insecure_skip_verify"`
}

type SOAPExecutor struct{ deps *Deps }

func (e *SOAPExecutor) Type() string { return domain.StageSOAP }
func (e *SOAPExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageSOAP, Label: "SOAP Call", Description: "Send an XML SOAP envelope; response converted to JSON",
		Outcomes: []string{domain.OutcomeSuccess, domain.OutcomeFailure}}
}

func (e *SOAPExecutor) Execute(ctx context.Context, req *Request) *Result {
	var cfg SOAPConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	r := mapping.NewResolver(req.Ctx)
	endpoint := strings.TrimSpace(r.String(cfg.Endpoint, mapping.EscapeNone))
	if endpoint == "" {
		return failed(errors.New("endpoint is required"), false)
	}
	envelope := r.String(cfg.Envelope, mapping.EscapeXML)
	headers := map[string]string{}
	for _, h := range r.StringPairs(cfg.Headers) {
		headers[h[0]] = h[1]
	}
	action := r.String(cfg.SOAPAction, mapping.EscapeNone)
	if cfg.Version == "1.2" {
		ct := "application/soap+xml; charset=utf-8"
		if action != "" {
			ct += fmt.Sprintf(`; action="%s"`, action)
		}
		setDefault(headers, "Content-Type", ct)
	} else {
		setDefault(headers, "Content-Type", "text/xml; charset=utf-8")
		if action != "" {
			setDefault(headers, "SOAPAction", fmt.Sprintf(`"%s"`, action))
		}
	}
	q := make(map[string][]string)
	applyAuth(r, cfg.Auth, headers, q)
	rh := &resolvedHTTP{Method: http.MethodPost, URL: endpoint, Headers: headers, Body: envelope, rawBody: []byte(envelope)}
	res := &Result{Request: maskHTTP(rh), Missing: r.Missing}

	if req.MockResponse != nil {
		res.Status, res.Meta = StatusCompleted, map[string]any{"mocked": true}
		if s, ok := req.MockResponse.(string); ok && strings.HasPrefix(strings.TrimSpace(s), "<") {
			doc, err := xmljson.Convert([]byte(s))
			if err != nil {
				return failed(fmt.Errorf("mock response is not valid XML: %w", err), false)
			}
			res.Response = pickBody(doc, cfg.KeepEnvelope)
		} else {
			res.Response = req.MockResponse
		}
		return res
	}
	if req.DryRun {
		res.Status, res.Meta = StatusCompleted, map[string]any{"dry_run": true}
		return res
	}
	status, hdrs, body, dur, err := sendHTTP(ctx, e.deps.HTTP, req.Timeout, rh, cfg.InsecureSkipVerify)
	res.Meta = map[string]any{"status_code": status, "headers": hdrs, "duration_ms": dur.Milliseconds(), "raw_xml": truncate(string(body), 64<<10)}
	if err != nil {
		res.Status, res.Error, res.Retryable = StatusFailed, err.Error(), isRetryableErr(err)
		return res
	}
	doc, perr := xmljson.Convert(body)
	if perr != nil {
		res.Status, res.Error = StatusFailed, "invalid XML response: "+perr.Error()
		res.Response = string(body)
		res.Retryable = status >= 500
		return res
	}
	res.Response = pickBody(doc, cfg.KeepEnvelope)
	if fault, isFault := xmljson.SOAPFault(xmljson.SOAPBody(doc)); isFault {
		res.Status, res.Outcome, res.Error = StatusFailed, domain.OutcomeFailure, "SOAP fault: "+fault
		return res
	}
	if status >= 400 {
		res.Status, res.Error, res.Retryable = StatusFailed, fmt.Sprintf("unexpected HTTP status %d", status), status >= 500
		return res
	}
	res.Status, res.Outcome = StatusCompleted, domain.OutcomeSuccess
	return res
}

func pickBody(doc map[string]any, keep bool) any {
	if keep {
		return doc
	}
	return xmljson.SOAPBody(doc)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
