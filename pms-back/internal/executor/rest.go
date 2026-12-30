package executor

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pms/internal/domain"
	"pms/internal/mapping"
	"pms/internal/xmljson"
)

// HTTPAuth is shared by REST, SOAP and webhook actions.
type HTTPAuth struct {
	Type     string `json:"type"` // none | bearer | basic | api_key
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	KeyName  string `json:"key_name,omitempty"`
	KeyValue string `json:"key_value,omitempty"`
	In       string `json:"in,omitempty"` // header | query
}

type RESTConfig struct {
	Method      string       `json:"method"`
	URL         string       `json:"url"`
	Query       []mapping.KV `json:"query"`
	Headers     []mapping.KV `json:"headers"`
	Auth        HTTPAuth     `json:"auth"`
	BodyMode    string       `json:"body_mode"` // none | json | mapping | raw | form
	Body        string       `json:"body"`
	BodyMapping []mapping.KV `json:"body_mapping"`
	ContentType string       `json:"content_type"`
	// Comma separated codes or classes, e.g. "2xx,404". Default "2xx".
	SuccessCodes string `json:"success_codes"`
	// auto | json | text | xml
	ResponseType       string `json:"response_type"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	// When true a non-success status completes the stage with outcome "failure"
	// (routable) instead of failing it.
	ContinueOnError bool `json:"continue_on_error"`
}

type RESTExecutor struct{ deps *Deps }

func (e *RESTExecutor) Type() string { return domain.StageREST }
func (e *RESTExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageREST, Label: "REST API Call", Description: "Call an HTTP/JSON endpoint",
		Outcomes: []string{domain.OutcomeSuccess, domain.OutcomeFailure}}
}

// resolvedHTTP is what the UI displays as "resolved request".
type resolvedHTTP struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    any               `json:"body,omitempty"`
	rawBody []byte
}

func (e *RESTExecutor) Execute(ctx context.Context, req *Request) *Result {
	var cfg RESTConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	r := mapping.NewResolver(req.Ctx)
	rh, err := buildREST(r, &cfg)
	res := &Result{Request: maskHTTP(rh), Missing: r.Missing}
	if err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		return res
	}
	return e.do(ctx, req, rh, &cfg, res)
}

func buildREST(r *mapping.Resolver, cfg *RESTConfig) (*resolvedHTTP, error) {
	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := strings.TrimSpace(r.String(cfg.URL, mapping.EscapeNone))
	if rawURL == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	q := u.Query()
	for _, p := range r.StringPairs(cfg.Query) {
		q.Add(p[0], p[1])
	}
	headers := map[string]string{}
	for _, h := range r.StringPairs(cfg.Headers) {
		headers[h[0]] = h[1]
	}
	applyAuth(r, cfg.Auth, headers, q)
	u.RawQuery = q.Encode()

	rh := &resolvedHTTP{Method: method, URL: u.String(), Headers: headers}
	switch strings.ToLower(cfg.BodyMode) {
	case "", "none":
	case "json":
		body, err := r.ResolveJSONTemplate(cfg.Body)
		rh.Body = body
		if err != nil {
			return rh, err
		}
		rh.rawBody, _ = json.Marshal(body)
		setDefault(headers, "Content-Type", firstNonEmpty(cfg.ContentType, "application/json"))
	case "mapping":
		obj, err := r.BuildObject(cfg.BodyMapping)
		if err != nil {
			return rh, err
		}
		rh.Body = obj
		rh.rawBody, _ = json.Marshal(obj)
		setDefault(headers, "Content-Type", firstNonEmpty(cfg.ContentType, "application/json"))
	case "form":
		form := url.Values{}
		for _, p := range r.StringPairs(cfg.BodyMapping) {
			form.Add(p[0], p[1])
		}
		rh.Body = form.Encode()
		rh.rawBody = []byte(form.Encode())
		setDefault(headers, "Content-Type", "application/x-www-form-urlencoded")
	case "raw":
		s := r.String(cfg.Body, mapping.EscapeNone)
		rh.Body = s
		rh.rawBody = []byte(s)
		setDefault(headers, "Content-Type", firstNonEmpty(cfg.ContentType, "text/plain"))
	default:
		return rh, fmt.Errorf("unknown body_mode %q", cfg.BodyMode)
	}
	setDefault(headers, "Accept", "application/json, */*")
	return rh, nil
}

func applyAuth(r *mapping.Resolver, a HTTPAuth, headers map[string]string, q url.Values) {
	switch strings.ToLower(a.Type) {
	case "bearer":
		headers["Authorization"] = "Bearer " + r.String(a.Token, mapping.EscapeNone)
	case "basic":
		cred := r.String(a.Username, mapping.EscapeNone) + ":" + r.String(a.Password, mapping.EscapeNone)
		headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(cred))
	case "api_key":
		name := firstNonEmpty(r.String(a.KeyName, mapping.EscapeNone), "X-API-Key")
		val := r.String(a.KeyValue, mapping.EscapeNone)
		if strings.ToLower(a.In) == "query" {
			q.Set(name, val)
		} else {
			headers[name] = val
		}
	}
}

func (e *RESTExecutor) do(ctx context.Context, req *Request, rh *resolvedHTTP, cfg *RESTConfig, res *Result) *Result {
	if req.MockResponse != nil {
		res.Status, res.Response = StatusCompleted, req.MockResponse
		res.Meta = map[string]any{"status_code": 200, "mocked": true}
		return res
	}
	if req.DryRun {
		res.Status = StatusCompleted
		res.Meta = map[string]any{"dry_run": true}
		return res
	}
	status, hdrs, body, dur, err := sendHTTP(ctx, e.deps.HTTP, req.Timeout, rh, cfg.InsecureSkipVerify)
	res.Meta = map[string]any{"status_code": status, "headers": hdrs, "duration_ms": dur.Milliseconds()}
	if err != nil {
		res.Status, res.Outcome, res.Error, res.Retryable = StatusFailed, domain.OutcomeFailure, err.Error(), isRetryableErr(err)
		return res
	}
	res.Response = parseBody(body, hdrs["Content-Type"], cfg.ResponseType)
	if !statusMatches(status, cfg.SuccessCodes) {
		msg := fmt.Sprintf("unexpected HTTP status %d", status)
		if cfg.ContinueOnError {
			res.Status, res.Outcome, res.Error = StatusCompleted, domain.OutcomeFailure, msg
			return res
		}
		res.Status, res.Outcome, res.Error = StatusFailed, domain.OutcomeFailure, msg
		res.Retryable = status >= 500 || status == 429 || status == 408
		return res
	}
	res.Status, res.Outcome = StatusCompleted, domain.OutcomeSuccess
	return res
}

func sendHTTP(ctx context.Context, client *http.Client, timeout time.Duration, rh *resolvedHTTP, insecure bool) (int, map[string]string, []byte, time.Duration, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if insecure {
		c := *client
		if ob, ok := client.Transport.(*Outbound); ok {
			c.Transport = ob.Insecure() // keep the SSRF guard, bulkhead and breaker
		} else {
			c.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // user opt-in
		}
		client = &c
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var bodyReader io.Reader
	if rh.rawBody != nil {
		bodyReader = bytes.NewReader(rh.rawBody)
	}
	hreq, err := http.NewRequestWithContext(ctx, rh.Method, rh.URL, bodyReader)
	if err != nil {
		return 0, nil, nil, 0, err
	}
	for k, v := range rh.Headers {
		hreq.Header.Set(k, v)
	}
	if tid := TraceID(ctx); tid != "" && hreq.Header.Get("traceparent") == "" {
		hreq.Header.Set("traceparent", traceParent(tid))
	}
	start := time.Now()
	resp, err := client.Do(hreq)
	if err != nil {
		return 0, nil, nil, time.Since(start), err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	dur := time.Since(start)
	hdrs := map[string]string{}
	for k := range resp.Header {
		hdrs[k] = resp.Header.Get(k)
	}
	return resp.StatusCode, hdrs, body, dur, err
}

func parseBody(body []byte, contentType, responseType string) any {
	rt := strings.ToLower(responseType)
	ct := strings.ToLower(contentType)
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return map[string]any{}
	}
	if rt == "text" {
		return string(body)
	}
	if rt == "xml" || (rt != "json" && (strings.Contains(ct, "xml") || trimmed[0] == '<')) {
		if doc, err := xmljson.Convert(body); err == nil {
			return doc
		}
		return string(body)
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err == nil {
		return v
	}
	return string(body)
}

func statusMatches(code int, spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		spec = "2xx"
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if len(part) == 3 && strings.HasSuffix(part, "xx") {
			if strconv.Itoa(code)[0] == part[0] {
				return true
			}
			continue
		}
		if lo, hi, ok := strings.Cut(part, "-"); ok {
			l, _ := strconv.Atoi(lo)
			h, _ := strconv.Atoi(hi)
			if code >= l && code <= h {
				return true
			}
			continue
		}
		if n, err := strconv.Atoi(part); err == nil && n == code {
			return true
		}
	}
	return false
}

func isRetryableErr(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection refused") || strings.Contains(s, "EOF") || strings.Contains(s, "reset by peer")
}

// maskHTTP hides credentials in the stored/displayed resolved request.
func maskHTTP(rh *resolvedHTTP) any {
	if rh == nil {
		return nil
	}
	cp := *rh
	cp.Headers = map[string]string{}
	for k, v := range rh.Headers {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "cookie" || strings.Contains(lk, "api-key") || strings.Contains(lk, "apikey") ||
			strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") {
			v = maskValue(v)
		}
		cp.Headers[k] = v
	}
	cp.URL = maskURL(rh.URL)
	return cp
}

func maskValue(v string) string {
	if len(v) > 10 {
		return v[:6] + "…(masked)"
	}
	return "(masked)"
}

// sensitiveParam reports query parameter names that usually carry credentials.
func sensitiveParam(name string) bool {
	n := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(name))
	switch n {
	case "key", "apikey", "token", "accesstoken", "authtoken", "secret", "clientsecret", "password", "pass", "pwd",
		"signature", "sig", "code", "auth", "authorization", "sessionid", "session":
		return true
	}
	return strings.HasSuffix(n, "token") || strings.HasSuffix(n, "secret") || strings.HasSuffix(n, "apikey") || strings.HasSuffix(n, "password")
}

// maskURL masks credential-like query parameters and userinfo in a URL
// (api_key=… in the query string, https://user:pass@host).
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.RawQuery == "" && u.User == nil) {
		return raw
	}
	if u.User != nil {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), "masked")
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k, vs := range q {
			if sensitiveParam(k) {
				for i := range vs {
					vs[i] = maskValue(vs[i])
				}
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}

func setDefault(h map[string]string, k, v string) {
	for existing := range h {
		if strings.EqualFold(existing, k) {
			return
		}
	}
	h[k] = v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
