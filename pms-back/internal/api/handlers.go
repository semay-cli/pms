package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/auth"
	"pms/internal/domain"
	"pms/internal/engine"
	"pms/internal/executor"
	"pms/internal/logging"
	"pms/internal/mapping"
	"pms/internal/rules"
	"pms/internal/seed"
	"pms/internal/store"
)

// ------------------------------------------------------------------ system

func (s *Server) health(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
	defer cancel()
	dbOK := s.Store.Pool.Ping(ctx) == nil
	status := fiber.StatusOK
	if !dbOK {
		status = fiber.StatusServiceUnavailable
	}
	return c.Status(status).JSON(fiber.Map{"status": map[bool]string{true: "ok", false: "degraded"}[dbOK], "database": dbOK, "time": time.Now().UTC()})
}

func (s *Server) publicConfig(c *fiber.Ctx) error {
	kc := s.Cfg.Keycloak
	pub := kc.PublicURL
	if pub == "" {
		pub = kc.URL
	}
	return c.JSON(fiber.Map{
		"keycloak_enabled": kc.Enabled,
		"keycloak":         fiber.Map{"url": pub, "realm": kc.Realm, "client_id": kc.ClientID},
		"broker":           s.Cfg.Broker,
		"app_env":          s.Cfg.AppEnv,
		"roles":            []string{domain.RoleAdmin, domain.RoleApprover, domain.RoleOperator, domain.RoleAPIClient},
		"ui_allowed_roles": kc.UIRoles,
		"login_mode":       s.Cfg.UILogin,
		"api_docs":         s.Cfg.APIDocs,
	})
}

func (s *Server) me(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"principal": auth.Principal(c), "auth_enabled": s.Auth.Enabled()})
}

func (s *Server) stageTypes(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{
		"types":             s.Engine.Runner.Registry.Types(),
		"operators":         rules.Operators,
		"filters":           mapping.Filters,
		"functions":         []string{"fn.uuid", "fn.now", "fn.unix", "fn.unix_ms", "fn.date"},
		"automatic_actions": []string{"noop", "map", "set_status", "webhook", "delay", "log", "fail"},
	})
}

func (s *Server) stats(c *fiber.Ctx) error {
	st, err := s.Store.Stats(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(st)
}

// --------------------------------------------------------------- workflows

var wfKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_\-]{1,62}$`)

func (s *Server) listWorkflows(c *fiber.Ctx) error {
	ws, err := s.Store.ListWorkflows(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(ws)
}

func (s *Server) getWorkflow(c *fiber.Ctx) error {
	w, err := s.Store.GetWorkflow(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	return c.JSON(w)
}

type workflowBody struct {
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

func (s *Server) createWorkflow(c *fiber.Ctx) error {
	var b workflowBody
	if err := c.BodyParser(&b); err != nil {
		return bad("invalid JSON body")
	}
	b.Key = strings.TrimSpace(strings.ToLower(b.Key))
	if !wfKeyRe.MatchString(b.Key) {
		return bad("key must be 2-63 chars of lowercase letters, digits, _ or -, starting with a letter")
	}
	if strings.TrimSpace(b.Name) == "" {
		b.Name = b.Key
	}
	w, err := s.Store.CreateWorkflow(c.Context(), &domain.Workflow{Key: b.Key, Name: b.Name, Description: b.Description, Tags: b.Tags, CreatedBy: actor(c)})
	if err != nil {
		return err
	}
	// every workflow starts with an empty draft v1
	if _, err := s.Store.CreateVersion(c.Context(), w.ID, "", actor(c)); err != nil {
		return err
	}
	w, _ = s.Store.GetWorkflow(c.Context(), w.ID)
	return c.Status(fiber.StatusCreated).JSON(w)
}

func (s *Server) updateWorkflow(c *fiber.Ctx) error {
	var b workflowBody
	if err := c.BodyParser(&b); err != nil {
		return bad("invalid JSON body")
	}
	w, err := s.Store.GetWorkflow(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	w, err = s.Store.UpdateWorkflow(c.Context(), w.ID, b.Name, b.Description, b.Tags)
	if err != nil {
		return err
	}
	return c.JSON(w)
}

func (s *Server) deleteWorkflow(c *fiber.Ctx) error {
	w, err := s.Store.GetWorkflow(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	if err := s.Store.DeleteWorkflow(c.Context(), w.ID); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) listVersions(c *fiber.Ctx) error {
	w, err := s.Store.GetWorkflow(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	vs, err := s.Store.ListVersions(c.Context(), w.ID)
	if err != nil {
		return err
	}
	return c.JSON(vs)
}

func (s *Server) createVersion(c *fiber.Ctx) error {
	var b struct {
		FromVersionID string `json:"from_version_id"`
	}
	_ = c.BodyParser(&b)
	w, err := s.Store.GetWorkflow(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	v, err := s.Store.CreateVersion(c.Context(), w.ID, b.FromVersionID, actor(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(v)
}

func (s *Server) getVersion(c *fiber.Ctx) error {
	v, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	if v.Status != domain.VersionDraft {
		if n, err := s.Store.ActiveOrderCount(c.Context(), v.ID); err == nil {
			v.ActiveOrders = &n
		}
	}
	return c.JSON(v)
}

// saveLiveVersion edits a published (or archived) version in place, without
// creating a draft. New orders and unfinished orders use the new definition
// from their next stage on. Body: the version definition plus optional
// expected_revision (optimistic lock) and note.
func (s *Server) saveLiveVersion(c *fiber.Ctx) error {
	var body struct {
		domain.WorkflowVersion
		ExpectedRevision int    `json:"expected_revision"`
		Note             string `json:"note"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return bad("invalid definition: " + err.Error())
	}
	cur, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	if cur.Status == domain.VersionDraft {
		return fiber.NewError(fiber.StatusConflict, "this version is a draft; save it with PUT /versions/{id} (live edit is for published versions)")
	}
	def := &body.WorkflowVersion
	issues := s.Engine.Validate(def)
	for _, i := range issues {
		if i.Level == "error" {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{
				"error": "live edit refused: the workflow has validation errors (a published version must stay runnable)", "status": 422, "issues": issues})
		}
	}
	res, err := s.Store.SaveLiveDefinition(c.Context(), c.Params("versionId"), def, body.ExpectedRevision, actor(c), strings.TrimSpace(body.Note))
	if err != nil {
		return err
	}
	logging.From(c.Context(), s.Log).Info("workflow version edited live",
		zap.String("version_id", res.Version.ID), zap.String("workflow", res.Version.WorkflowKey), zap.Int("version", res.Version.Version),
		zap.Int("revision", res.Version.Revision), zap.Int("active_orders", res.ActiveOrders), zap.String("by", actor(c)))
	res.Version.ActiveOrders = &res.ActiveOrders
	return c.JSON(fiber.Map{"version": res.Version, "issues": issues, "active_orders": res.ActiveOrders})
}

func (s *Server) listVersionRevisions(c *fiber.Ctx) error {
	if _, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId")); err != nil {
		return err
	}
	revs, err := s.Store.ListVersionRevisions(c.Context(), c.Params("versionId"))
	if err != nil {
		return err
	}
	return c.JSON(revs)
}

func (s *Server) getVersionRevision(c *fiber.Ctx) error {
	n, err := c.ParamsInt("revision")
	if err != nil || n < 1 {
		return bad("revision must be a positive number")
	}
	r, err := s.Store.GetVersionRevision(c.Context(), c.Params("versionId"), n)
	if err != nil {
		return err
	}
	return c.JSON(r)
}

func (s *Server) saveVersion(c *fiber.Ctx) error {
	var def domain.WorkflowVersion
	if err := json.Unmarshal(c.Body(), &def); err != nil {
		return bad("invalid definition: " + err.Error())
	}
	v, err := s.Store.SaveDefinition(c.Context(), c.Params("versionId"), &def)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"version": v, "issues": s.Engine.Validate(v)})
}

func (s *Server) validateVersion(c *fiber.Ctx) error {
	v, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"issues": s.Engine.Validate(v)})
}

func (s *Server) publishVersion(c *fiber.Ctx) error {
	v, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	issues := s.Engine.Validate(v)
	for _, i := range issues {
		if i.Level == "error" {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"error": "workflow has validation errors", "issues": issues})
		}
	}
	if err := s.Store.PublishVersion(c.Context(), v.ID, actor(c)); err != nil {
		return err
	}
	v, _ = s.Store.GetVersion(c.Context(), nil, v.ID)
	return c.JSON(fiber.Map{"version": v, "issues": issues})
}

func (s *Server) archiveVersion(c *fiber.Ctx) error {
	if err := s.Store.SetVersionStatus(c.Context(), c.Params("versionId"), domain.VersionArchived); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"status": "archived"})
}

// restoreVersion makes an archived version publishable again (status
// published). New orders without an explicit version still use the highest
// published version number.
func (s *Server) restoreVersion(c *fiber.Ctx) error {
	if err := s.Store.RestoreVersion(c.Context(), c.Params("versionId")); err != nil {
		return err
	}
	v, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"status": v.Status, "version": v})
}

func (s *Server) deleteVersion(c *fiber.Ctx) error {
	if err := s.Store.DeleteDraft(c.Context(), c.Params("versionId")); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// exportDoc is the portable JSON format for moving workflows between environments.
type exportDoc struct {
	Format   string                 `json:"format"`
	Workflow workflowBody           `json:"workflow"`
	Version  domain.WorkflowVersion `json:"version"`
}

func (s *Server) exportVersion(c *fiber.Ctx) error {
	v, err := s.Store.GetVersion(c.Context(), nil, c.Params("versionId"))
	if err != nil {
		return err
	}
	w, err := s.Store.GetWorkflow(c.Context(), v.WorkflowID)
	if err != nil {
		return err
	}
	for i := range v.Stages {
		v.Stages[i].ID = ""
		v.Stages[i].SampleResponse = nil
	}
	for i := range v.Transitions {
		v.Transitions[i].ID = ""
	}
	c.Set(fiber.HeaderContentDisposition, fmt.Sprintf(`attachment; filename="%s-v%d.json"`, w.Key, v.Version))
	return c.JSON(exportDoc{Format: "pms.workflow/v1", Workflow: workflowBody{Key: w.Key, Name: w.Name, Description: w.Description, Tags: w.Tags}, Version: *v})
}

// importWorkflow creates the workflow if needed and stores the definition as a
// new draft version.
func (s *Server) importWorkflow(c *fiber.Ctx) error {
	var doc exportDoc
	if err := json.Unmarshal(c.Body(), &doc); err != nil {
		return bad("invalid export document: " + err.Error())
	}
	if !wfKeyRe.MatchString(doc.Workflow.Key) {
		return bad("invalid workflow key in document")
	}
	ctx := c.Context()
	if c.QueryBool("dry_run") {
		plan, err := s.planImport(ctx, &doc)
		if err != nil {
			return err
		}
		return c.JSON(plan)
	}
	w, err := s.Store.GetWorkflow(ctx, doc.Workflow.Key)
	if errors.Is(err, store.ErrNotFound) {
		w, err = s.Store.CreateWorkflow(ctx, &domain.Workflow{Key: doc.Workflow.Key, Name: doc.Workflow.Name, Description: doc.Workflow.Description, Tags: doc.Workflow.Tags, CreatedBy: actor(c)})
	}
	if err != nil {
		return err
	}
	var draftID string
	if w.DraftVersionID != "" {
		draftID = w.DraftVersionID
	} else {
		v, err := s.Store.CreateVersion(ctx, w.ID, "", actor(c))
		if err != nil {
			return err
		}
		draftID = v.ID
	}
	doc.Version.Changelog = strings.TrimSpace("Imported. " + doc.Version.Changelog)
	v, err := s.Store.SaveDefinition(ctx, draftID, &doc.Version)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"workflow": w, "version": v, "issues": s.Engine.Validate(v)})
}

func (s *Server) testStage(c *fiber.Ctx) error {
	var req engine.TestRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return bad("invalid test request: " + err.Error())
	}
	res, err := s.Engine.TestStage(c.Context(), req)
	if err != nil {
		return err
	}
	return c.JSON(res)
}

// ------------------------------------------------------------------ orders

func (s *Server) initiateOrder(c *fiber.Ctx) error {
	var req engine.InitiateRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return bad("invalid JSON body: " + err.Error())
	}
	if k := c.Get("Idempotency-Key"); k != "" && req.IdempotencyKey == "" {
		req.IdempotencyKey = k
	}
	if ch := c.Get("X-Channel"); ch != "" && req.Channel == "" {
		req.Channel = ch
	}
	req.TraceParent = c.Get("traceparent")
	if req.AllowDraft && !auth.Principal(c).HasRole(domain.RoleAdmin) {
		return fiber.NewError(fiber.StatusForbidden, "only workflow_admin may run draft versions")
	}
	o, existing, err := s.Engine.Initiate(c.Context(), req, actor(c))
	if err != nil {
		return err
	}
	status := fiber.StatusAccepted
	if existing {
		status = fiber.StatusOK
	}
	return c.Status(status).JSON(fiber.Map{
		"order_id": o.ID, "reference": o.Reference, "status": o.Status, "workflow_key": o.WorkflowKey, "version": o.Version,
		"current_stage": o.CurrentStageKey, "idempotent_replay": existing, "channel": o.Channel,
		"tracking_url": "/api/v1/orders/" + o.ID, "trace_id": o.Metadata["trace_id"],
	})
}

func (s *Server) listOrders(c *fiber.Ctx) error {
	f := store.OrderFilter{Status: c.Query("status"), WorkflowKey: c.Query("workflow"), Channel: c.Query("channel"), Search: c.Query("q"),
		FailedStage: c.Query("failed_stage"), Stalled: time.Duration(c.QueryInt("stalled_minutes", 0)) * time.Minute,
		Limit: c.QueryInt("limit", 50), Offset: c.QueryInt("offset", 0)}
	orders, total, err := s.Store.ListOrders(c.Context(), f)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": orders, "total": total})
}

func (s *Server) getOrder(c *fiber.Ctx) error {
	ctx := c.Context()
	o, err := s.Store.GetOrder(ctx, nil, c.Params("orderId"), false)
	if err != nil {
		return err
	}
	execs, err := s.Store.ListExecutions(ctx, o.ID)
	if err != nil {
		return err
	}
	tasks, err := s.Store.ListTasks(ctx, store.TaskFilter{OrderID: o.ID})
	if err != nil {
		return err
	}
	// current/failed stage with the operator flags, so clients know whether
	// skip / retry are allowed before trying.
	var current, failed fiber.Map
	if v, err := s.Engine.Version(ctx, o.VersionID); err == nil {
		info := func(st *domain.Stage) fiber.Map {
			return fiber.Map{"key": st.Key, "name": st.Name, "type": st.Type, "skippable": st.CanSkip(), "retryable": st.CanRetry()}
		}
		if st := v.StageByKey(o.CurrentStageKey); st != nil {
			current = info(st)
		}
		if st := v.StageByKey(o.FailedStageKey); st != nil {
			failed = info(st)
		}
	}
	history := make([]fiber.Map, 0, len(execs))
	for _, e := range execs {
		history = append(history, fiber.Map{"execution_id": e.ID, "stage_key": e.StageKey, "stage_name": e.StageName, "stage_type": e.StageType,
			"status": e.Status, "outcome": e.Outcome, "attempt": e.Attempt, "error": e.Error, "started_at": e.StartedAt,
			"finished_at": e.FinishedAt, "duration_ms": e.DurationMS, "is_compensation": e.IsCompensation})
	}
	if c.Query("include_context", "true") == "false" {
		o.Context = nil
	}
	return c.JSON(fiber.Map{"order": o, "current_stage": current, "failed_stage": failed, "history": history, "approvals": tasks})
}

func (s *Server) retryOrder(c *fiber.Ctx) error {
	var req engine.RetryRequest
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &req); err != nil {
			return bad("invalid JSON body")
		}
	}
	o, err := s.Engine.Retry(c.Context(), c.Params("orderId"), req, actor(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"order_id": o.ID, "status": o.Status, "current_stage": o.CurrentStageKey, "run_seq": o.RunSeq})
}

func (s *Server) cancelOrder(c *fiber.Ctx) error {
	var req engine.CancelRequest
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &req); err != nil {
			return bad("invalid JSON body")
		}
	}
	o, err := s.Engine.Cancel(c.Context(), c.Params("orderId"), req, actor(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"order_id": o.ID, "status": o.Status, "cancel_reason": o.CancelReason, "cancelled_by": o.CancelledBy})
}

func (s *Server) skipStage(c *fiber.Ctx) error {
	var req engine.SkipRequest
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &req); err != nil {
			return bad("invalid JSON body")
		}
	}
	o, err := s.Engine.Skip(c.Context(), c.Params("orderId"), req, actor(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"order_id": o.ID, "status": o.Status, "current_stage": o.CurrentStageKey})
}

func (s *Server) resumeOrder(c *fiber.Ctx) error {
	o, err := s.Engine.Resume(c.Context(), c.Params("orderId"), actor(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"order_id": o.ID, "status": o.Status, "current_stage": o.CurrentStageKey})
}

func (s *Server) orderExecutions(c *fiber.Ctx) error {
	o, err := s.Store.GetOrder(c.Context(), nil, c.Params("orderId"), false)
	if err != nil {
		return err
	}
	ex, err := s.Store.ListExecutions(c.Context(), o.ID)
	if err != nil {
		return err
	}
	return c.JSON(ex)
}

func (s *Server) orderEvents(c *fiber.Ctx) error {
	o, err := s.Store.GetOrder(c.Context(), nil, c.Params("orderId"), false)
	if err != nil {
		return err
	}
	ev, err := s.Store.ListEvents(c.Context(), o.ID)
	if err != nil {
		return err
	}
	return c.JSON(ev)
}

// --------------------------------------------------------------- approvals

func (s *Server) listApprovals(c *fiber.Ctx) error {
	f := store.TaskFilter{Status: c.Query("status", "pending"), OrderID: c.Query("order_id"), Limit: c.QueryInt("limit", 200)}
	if f.Status == "all" {
		f.Status = ""
	}
	p := auth.Principal(c)
	if c.QueryBool("mine", false) && !p.HasRole() { // admins see everything
		f.Roles = p.Roles
	}
	tasks, err := s.Store.ListTasks(c.Context(), f)
	if err != nil {
		return err
	}
	return c.JSON(tasks)
}

func (s *Server) getApproval(c *fiber.Ctx) error {
	t, err := s.Store.GetTask(c.Context(), nil, c.Params("id"), false)
	if err != nil {
		return err
	}
	return c.JSON(t)
}

func (s *Server) decideApproval(c *fiber.Ctx) error {
	var req engine.DecisionRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return bad("invalid JSON body")
	}
	t, err := s.Engine.Decide(c.Context(), c.Params("id"), req, auth.Principal(c))
	if err != nil {
		return err
	}
	return c.JSON(t)
}

// ------------------------------------------------------ connections / vars

var pwRe = regexp.MustCompile(`(password=)([^\s]+)`)

func maskDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), "****")
			return u.String()
		}
	}
	return pwRe.ReplaceAllString(dsn, "${1}****")
}

func (s *Server) listConnections(c *fiber.Ctx) error {
	cs, err := s.Store.ListConnections(c.Context())
	if err != nil {
		return err
	}
	for i := range cs {
		cs[i].DSN = maskDSN(cs[i].DSN)
	}
	return c.JSON(cs)
}

func (s *Server) connectionNames(c *fiber.Ctx) error {
	cs, err := s.Store.ListConnections(c.Context())
	if err != nil {
		return err
	}
	out := make([]fiber.Map, 0, len(cs))
	for _, x := range cs {
		out = append(out, fiber.Map{"name": x.Name, "driver": x.Driver, "read_only": x.ReadOnly, "description": x.Description})
	}
	return c.JSON(out)
}

func (s *Server) saveConnection(c *fiber.Ctx) error {
	var conn domain.Connection
	if err := json.Unmarshal(c.Body(), &conn); err != nil {
		return bad("invalid JSON body")
	}
	conn.ID = c.Params("id")
	if strings.TrimSpace(conn.Name) == "" {
		return bad("name is required")
	}
	if conn.ID == "" && conn.DSN == "" {
		return bad("dsn is required")
	}
	if strings.Contains(conn.DSN, "****") {
		conn.DSN = "" // masked value echoed back: keep stored DSN
	}
	out, err := s.Store.UpsertConnection(c.Context(), &conn)
	if err != nil {
		return err
	}
	out.DSN = maskDSN(out.DSN)
	return c.JSON(out)
}

func (s *Server) deleteConnection(c *fiber.Ctx) error {
	if err := s.Store.DeleteConnection(c.Context(), c.Params("id")); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) testConnection(c *fiber.Ctx) error {
	conn, err := s.Store.GetConnection(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	if err := executor.TestConnection(c.Context(), conn); err != nil {
		return c.JSON(fiber.Map{"ok": false, "error": err.Error()})
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ---------------------------------------------------------------- channels

var channelKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_\-]{0,62}$`)

func (s *Server) listChannels(c *fiber.Ctx) error {
	cs, err := s.Store.ListChannels(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": cs, "default_channel": s.Cfg.DefaultChannel, "channel_required": s.Cfg.ChannelRequired})
}

func (s *Server) getChannel(c *fiber.Ctx) error {
	ch, err := s.Store.GetChannel(c.Context(), c.Params("key"))
	if err != nil {
		return err
	}
	return c.JSON(ch)
}

// saveChannel creates (POST) or updates (PUT /channels/:key) a channel.
func (s *Server) saveChannel(c *fiber.Ctx) error {
	var ch domain.Channel
	ch.Enabled = true
	if err := json.Unmarshal(c.Body(), &ch); err != nil {
		return bad("invalid JSON body")
	}
	ch.Key = strings.ToLower(strings.TrimSpace(ch.Key))
	if k := c.Params("key"); k != "" {
		if ch.Key != "" && ch.Key != k {
			return bad("channel key cannot be changed (create a new channel instead)")
		}
		ch.Key = k
		if _, err := s.Store.GetChannel(c.Context(), k); err != nil {
			return err
		}
	} else if _, err := s.Store.GetChannel(c.Context(), ch.Key); err == nil {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("channel %q already exists", ch.Key))
	}
	if !channelKeyRe.MatchString(ch.Key) {
		return bad("key must be lower case letters, digits, _ or - and start with a letter")
	}
	if strings.TrimSpace(ch.Name) == "" {
		ch.Name = ch.Key
	}
	clean := []string{}
	for _, w := range ch.AllowedWorkflows {
		if w = strings.TrimSpace(w); w != "" {
			clean = append(clean, w)
		}
	}
	ch.AllowedWorkflows = clean
	out, err := s.Store.UpsertChannel(c.Context(), &ch)
	if err != nil {
		return err
	}
	status := fiber.StatusOK
	if c.Method() == fiber.MethodPost {
		status = fiber.StatusCreated
	}
	return c.Status(status).JSON(out)
}

func (s *Server) deleteChannel(c *fiber.Ctx) error {
	if c.Params("key") == s.Cfg.DefaultChannel {
		return fiber.NewError(fiber.StatusConflict, "the default channel (DEFAULT_CHANNEL) cannot be deleted; disable it instead")
	}
	if err := s.Store.DeleteChannel(c.Context(), c.Params("key")); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) listVariables(c *fiber.Ctx) error {
	vs, err := s.Store.ListVariables(c.Context())
	if err != nil {
		return err
	}
	for i := range vs {
		if vs[i].IsSecret {
			vs[i].Value = ""
		}
	}
	return c.JSON(vs)
}

func (s *Server) saveVariable(c *fiber.Ctx) error {
	var v domain.Variable
	if err := json.Unmarshal(c.Body(), &v); err != nil {
		return bad("invalid JSON body")
	}
	v.ID = c.Params("id")
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(v.Key) {
		return bad("key must be an identifier (letters, digits, _)")
	}
	out, err := s.Store.UpsertVariable(c.Context(), &v)
	if err != nil {
		return err
	}
	if out.IsSecret {
		out.Value = ""
	}
	return c.JSON(out)
}

func (s *Server) deleteVariable(c *fiber.Ctx) error {
	if err := s.Store.DeleteVariable(c.Context(), c.Params("id")); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// -------------------------------------------------------------- operations

// seedDemo installs the demo variables, mock connection, mock lookup schema
// and demo workflows (only what is missing; UI edits are kept).
func (s *Server) seedDemo(c *fiber.Ctx) error {
	if err := seed.Run(c.Context(), s.Store, s.Cfg); err != nil {
		return err
	}
	keys := []string{}
	for _, d := range seed.Demos() {
		keys = append(keys, d.Key)
	}
	return c.JSON(fiber.Map{"status": "ok", "workflows": keys})
}

func (s *Server) brokerStats(c *fiber.Ctx) error {
	st, err := s.Broker.Stats(c.Context())
	if err != nil {
		return c.JSON(fiber.Map{"error": err.Error(), "stats": st})
	}
	return c.JSON(st)
}

func (s *Server) peekDLQ(c *fiber.Ctx) error {
	items, err := s.Broker.PeekDLQ(c.Context(), c.QueryInt("limit", 50))
	if err != nil {
		return err
	}
	return c.JSON(items)
}

func (s *Server) replayDLQ(c *fiber.Ctx) error {
	var b struct {
		Max int `json:"max"`
	}
	_ = c.BodyParser(&b)
	n, err := s.Broker.ReplayDLQ(c.Context(), b.Max)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"replayed": n})
}
