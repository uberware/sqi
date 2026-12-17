// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// productWaker is the part of [scheduler.Scheduler] the product handler uses:
// the wake for the tasks a submission made ready.
type productWaker interface {
	WakeQueueForTasks(queueID, farmID string, tasks int)
}

type productHandler struct {
	catalog   *product.Catalog
	submitter JobSubmitter
	sched     productWaker
	store     store.Store
	logger    *slog.Logger
	// ownerLookup validates a submit-as owner override against known users.
	// Nil disables validation (auth.validate_job_owner = false).
	ownerLookup ownerLookup
	// exprDeadline is the wall-clock allowance for one submission's expression
	// evaluation (config openjd.expr_submission_deadline); zero disables it.
	// This route submits an operator-installed template, but the parameters
	// are the client's and submission re-evaluates every expression with them
	// bound, so the deadline applies here as on POST /api/v1/jobs.
	exprDeadline time.Duration
	// exprLimits is the operator's configured EXPR budget
	// (config openjd.expr_*), applied when this handler validates a
	// client-supplied product template on POST/PUT /api/v1/products. The job
	// routes take theirs from the Submitter; this route has none. The zero
	// value means the defaults.
	//
	// Do not set [openjd.ExprLimits.Deadline] here. The handler is built once
	// and reused, so a stored deadline would be a single absolute instant that
	// refuses every request once it passed. [openjd.ValidateWithBudget]
	// overwrites the field from ValidateOptions.Deadline, which
	// templateValidateOptions computes per request.
	exprLimits openjd.ExprLimits
	// notifier pushes a labels event after a product's default labels are
	// set. May be nil (no push).
	notifier ws.Notifier
}

// newProductHandler returns a productHandler wired to the given catalog,
// submitter, scheduler, and store. validateOwner controls whether a submit-as
// owner override is checked against known users (config.AuthConfig.ValidateJobOwner).
// exprDeadline is the wall-clock allowance for one submission's expression
// evaluation; zero disables the deadline. exprLimits is the operator's EXPR
// budget for the client-supplied templates this route's create/update handlers
// validate; the zero value means the defaults.
func newProductHandler(
	catalog *product.Catalog,
	submitter JobSubmitter,
	sched *scheduler.Scheduler,
	st store.Store,
	logger *slog.Logger,
	validateOwner bool,
	exprDeadline time.Duration,
	exprLimits openjd.ExprLimits,
) *productHandler {
	h := &productHandler{
		catalog: catalog, submitter: submitter, store: st, logger: logger,
		ownerLookup:  newOwnerLookup(st, validateOwner),
		exprDeadline: exprDeadline,
		exprLimits:   exprLimits,
	}
	// A nil *scheduler.Scheduler stored in the interface would not compare
	// equal to nil, so the submit handler's nil check would call through it.
	if sched != nil {
		h.sched = sched
	}
	return h
}

// productHandlerFor builds the product handler from cfg and deps.
//
// It is separate from [NewRouter] so a test can check the Config -> handler
// mapping; NewRouter returns only a chi.Mux, which hides a cfg field dropped
// at that call site. The same applies to internal/server's routerConfig.
func productHandlerFor(cfg Config, deps Deps, logger *slog.Logger) *productHandler {
	h := newProductHandler(deps.Products, deps.Submitter, deps.Scheduler, deps.Store, logger,
		cfg.ValidateJobOwner, cfg.ExprSubmissionDeadline, cfg.ExprLimits)
	// A nil *ws.Hub stored in the interface would not compare equal to nil.
	if deps.Hub != nil {
		h.notifier = deps.Hub
	}
	return h
}

// templateValidateOptions bounds one validation of a client-supplied product
// template: the operator's EXPR budget, plus this request's wall-clock
// deadline.
//
// POST /api/v1/products and PUT /api/v1/products/{name} accept an arbitrary
// template body, like the job-submission routes, and are anonymous when auth is
// off.
func (h *productHandler) templateValidateOptions() product.ValidateOptions {
	return product.ValidateOptions{
		EnforceLimits: true,
		ExprLimits:    h.exprLimits,
		Deadline:      exprDeadlineAt(h.exprDeadline),
	}
}

// writeTemplateProblem reports a [product.ValidateTemplate] failure.
//
// The wall-clock deadline is a 503 and everything else is a 400: a deadline
// means the server gave up, and the same body would validate on an idle
// machine. The submission routes answer 422 for an invalid template; this
// endpoint answers 400.
func (h *productHandler) writeTemplateProblem(w http.ResponseWriter, r *http.Request, err error) {
	if writeExprDeadlineProblem(w, r, h.logger, err,
		"products: template validation exceeded its expression deadline",
		exprDeadlineProblemDetail, h.exprDeadline) {
		return
	}
	writeProblem(w, r, http.StatusBadRequest, err.Error())
}

type productResponse struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Readme      string `json:"readme"`
	Category    string `json:"category"`
	Version     string `json:"version"`
	Source      string `json:"source"`
	Template    string `json:"template"`
	Format      string `json:"format"`
	// DefaultLabels are the labels every job submitted from the product
	// carries, [] when none.
	DefaultLabels []labelResponse `json:"default_labels"`
}

type createProductRequest struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Readme      string `json:"readme"`
	Category    string `json:"category"`
	Version     string `json:"version"`
	Template    string `json:"template"`
	Format      string `json:"format"`
}

// toProductResponse converts p, with defaults as its default labels.
func toProductResponse(p store.Product, defaults []store.Label) productResponse {
	return productResponse{
		Name: p.Name, Title: p.Title, Description: p.Description, Readme: p.Readme,
		Category: p.Category, Version: p.Version, Source: string(p.Source),
		Template: p.Template, Format: string(p.Format),
		DefaultLabels: toLabelResponses(defaults),
	}
}

// parameterUserInterfaceResponse mirrors openjd.ParameterUserInterface for the
// GET /products/{name}/parameters response.
type parameterUserInterfaceResponse struct {
	Control    string `json:"control"`
	Label      string `json:"label"`
	GroupLabel string `json:"group_label"`
	Decimals   *int   `json:"decimals"`
}

// pathFileFilterResponse mirrors openjd.PathFileFilter on the wire.
type pathFileFilterResponse struct {
	Label    string   `json:"label"`
	Patterns []string `json:"patterns"`
}

// itemConstraintResponse mirrors [openjd.ItemConstraint] for the wire. Item
// recurses once: RFC 0007 caps list nesting at list[list[T]].
type itemConstraintResponse struct {
	AllowedValues []string                `json:"allowed_values"`
	MinValue      *string                 `json:"min_value"`
	MaxValue      *string                 `json:"max_value"`
	MinLength     *int                    `json:"min_length"`
	MaxLength     *int                    `json:"max_length"`
	Item          *itemConstraintResponse `json:"item"`
}

// toItemConstraintResponse converts one item: level, recursing into the inner
// one. Returns nil for a nil input so a scalar parameter serializes item as
// null rather than an empty object.
func toItemConstraintResponse(c *openjd.ItemConstraint) *itemConstraintResponse {
	if c == nil {
		return nil
	}
	return &itemConstraintResponse{
		AllowedValues: c.AllowedValues,
		MinValue:      c.MinValue,
		MaxValue:      c.MaxValue,
		MinLength:     c.MinLength,
		MaxLength:     c.MaxLength,
		Item:          toItemConstraintResponse(c.Item),
	}
}

// productParameterResponse is one parsed job parameter, including userInterface
// hints, returned by GET /products/{name}/parameters.
type productParameterResponse struct {
	Name              string                          `json:"name"`
	Type              string                          `json:"type"`
	Description       string                          `json:"description"`
	Default           *string                         `json:"default"`
	AllowedValues     []string                        `json:"allowed_values"`
	MinValue          *string                         `json:"min_value"`
	MaxValue          *string                         `json:"max_value"`
	MinLength         *int                            `json:"min_length"`
	MaxLength         *int                            `json:"max_length"`
	ObjectType        string                          `json:"object_type"`
	DataFlow          string                          `json:"data_flow"`
	UserInterface     *parameterUserInterfaceResponse `json:"user_interface"`
	FileFilters       []pathFileFilterResponse        `json:"file_filters"`
	FileFilterDefault *pathFileFilterResponse         `json:"file_filter_default"`
	// Item carries a LIST[*] parameter's per-element constraints (RFC 0007's
	// nested item: block). Nil for a scalar parameter. The web form validates
	// each element against these.
	Item *itemConstraintResponse `json:"item"`
}

func toProductParameterResponse(p openjd.JobParameter) productParameterResponse {
	out := productParameterResponse{
		Name:          p.Name,
		Type:          string(p.Type),
		Description:   p.Description,
		Default:       p.Default,
		AllowedValues: p.AllowedValues,
		MinValue:      p.MinValue,
		MaxValue:      p.MaxValue,
		MinLength:     p.MinLength,
		MaxLength:     p.MaxLength,
		ObjectType:    string(p.ObjectType),
		DataFlow:      string(p.DataFlow),
		Item:          toItemConstraintResponse(p.Item),
	}
	if p.UserInterface != nil {
		out.UserInterface = &parameterUserInterfaceResponse{
			Control:    string(p.UserInterface.Control),
			Label:      p.UserInterface.Label,
			GroupLabel: p.UserInterface.GroupLabel,
			Decimals:   p.UserInterface.Decimals,
		}
		for _, f := range p.UserInterface.FileFilters {
			out.FileFilters = append(out.FileFilters, pathFileFilterResponse{Label: f.Label, Patterns: f.Patterns})
		}
		if d := p.UserInterface.FileFilterDefault; d != nil {
			out.FileFilterDefault = &pathFileFilterResponse{Label: d.Label, Patterns: d.Patterns}
		}
	}
	return out
}

// getProductParameters parses the named product's template and returns its job
// parameters (with userInterface hints) for the submission form. The template is
// stored verbatim and may be invalid; an unparseable template yields 422.
func (h *productHandler) getProductParameters(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.catalog.GetByName(ctx, nameParam(r))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "product not found")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "failed to load product")
		return
	}

	parseFormat := openjd.FormatYAML
	if p.Format == store.TemplateFormatJSON {
		parseFormat = openjd.FormatJSON
	}
	tmpl, parseErr := openjd.Parse([]byte(p.Template), parseFormat)
	if parseErr != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "product template is invalid: "+parseErr.Error())
		return
	}

	out := make([]productParameterResponse, len(tmpl.ParameterDefinitions))
	for i, param := range tmpl.ParameterDefinitions {
		out[i] = toProductParameterResponse(param)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *productHandler) listProducts(w http.ResponseWriter, r *http.Request) {
	list, err := h.catalog.List(r.Context())
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "failed to list products")
		return
	}
	defaults, err := productDefaultLabels(r.Context(), h.store, list...)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "products: listing default labels failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to list products")
		return
	}
	out := make([]productResponse, len(list))
	for i, p := range list {
		out[i] = toProductResponse(p, defaults[store.ProductLabelKey(p.Name)])
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *productHandler) getProduct(w http.ResponseWriter, r *http.Request) {
	p, err := h.catalog.GetByName(r.Context(), nameParam(r))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "product not found")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "failed to get product")
		return
	}
	defaults, err := productDefaultLabels(r.Context(), h.store, p)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "products: reading default labels failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to get product")
		return
	}
	writeJSON(w, http.StatusOK, toProductResponse(p, defaults[store.ProductLabelKey(p.Name)]))
}

func (h *productHandler) createProduct(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeProductBody(w, r, "")
	if !ok {
		return
	}
	created, err := h.catalog.Create(r.Context(), req)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeProblem(w, r, http.StatusConflict, "a product with that name already exists")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "failed to create product")
		return
	}
	writeJSON(w, http.StatusCreated, productResponseAfterWrite(r.Context(), h.store, h.logger, created))
}

func (h *productHandler) updateProduct(w http.ResponseWriter, r *http.Request) {
	name := nameParam(r)
	req, ok := h.decodeProductBody(w, r, name)
	if !ok {
		return
	}
	updated, err := h.catalog.Update(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, product.ErrReadOnly):
			writeProblem(w, r, http.StatusForbidden, "this product is read-only")
		case errors.Is(err, store.ErrNotFound):
			writeProblem(w, r, http.StatusNotFound, "product not found")
		default:
			writeProblem(w, r, http.StatusInternalServerError, "failed to update product")
		}
		return
	}
	writeJSON(w, http.StatusOK, productResponseAfterWrite(r.Context(), h.store, h.logger, updated))
}

// setProductLabelsRequest is the body of PUT /api/v1/products/{name}/labels.
// Labels is a pointer so a body without it is told apart from an empty list.
type setProductLabelsRequest struct {
	Labels *[]string `json:"labels"`
}

// putProductLabels replaces a product's default labels, the labels every job
// submitted from it carries. The product may be built-in or stored. The
// defaults are kept by name, so they outlive the product's deletion and apply
// again to a product later created under the same name.
func (h *productHandler) putProductLabels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req setProductLabelsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Labels == nil {
		writeProblem(w, r, http.StatusBadRequest, "labels is required")
		return
	}
	p, err := h.catalog.GetByName(ctx, nameParam(r))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "product not found")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "failed to load product")
		return
	}
	labels, err := h.store.SetProductLabels(ctx, p.Name, *req.Labels)
	if err != nil {
		if writeProductLabelProblem(w, r, err) {
			return
		}
		h.logger.ErrorContext(ctx, "products: setting default labels failed",
			slog.String("product", p.Name), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to set default labels")
		return
	}
	notifyLabels(h.notifier)
	writeJSON(w, http.StatusOK, toProductResponse(p, labels))
}

func (h *productHandler) deleteProduct(w http.ResponseWriter, r *http.Request) {
	err := h.catalog.Delete(r.Context(), nameParam(r))
	if err != nil {
		switch {
		case errors.Is(err, product.ErrReadOnly):
			writeProblem(w, r, http.StatusForbidden, "built-in products are read-only")
		case errors.Is(err, store.ErrNotFound):
			writeProblem(w, r, http.StatusNotFound, "product not found")
		default:
			writeProblem(w, r, http.StatusInternalServerError, "failed to delete product")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// submitProductRequest is the JSON body accepted by POST /api/v1/products/{name}/jobs.
type submitProductRequest struct {
	retryOverridesJSON

	FarmID     string            `json:"farm_id"`
	QueueID    string            `json:"queue_id"`
	Owner      string            `json:"owner"`
	Submitter  string            `json:"submitter"`
	Priority   int               `json:"priority"`
	Project    string            `json:"project"`
	Note       string            `json:"note"`
	Name       string            `json:"name"`
	Parameters map[string]string `json:"parameters"`

	EstimatedSeconds *int     `json:"estimated_seconds"`
	DependsOn        []string `json:"depends_on"`
	// Paused creates the job paused, so nothing runs until it is resumed.
	Paused bool `json:"paused"`
	// Labels names the labels the job carries besides the product's
	// defaults, matched ignoring case.
	Labels []string `json:"labels"`
}

// submitProductJob loads the named product's template and submits a job via
// the existing openjd.Submitter pipeline.
func (h *productHandler) submitProductJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.catalog.GetByName(ctx, nameParam(r))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "product not found")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "failed to load product")
		return
	}

	var req submitProductRequest
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeProblem(w, r, http.StatusBadRequest, bodyDecodeProblem(decErr))
		return
	}
	if req.FarmID == "" || req.QueueID == "" {
		writeProblem(w, r, http.StatusBadRequest, "farm_id and queue_id are required")
		return
	}
	if problem := req.validate(nil); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	if problem := validateEstimatedSeconds(req.EstimatedSeconds); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	note, problem := normalizeJobNote(req.Note)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	owner, submitter, identityProblem, identityStatus := bindSubmitIdentity(ctx, h.ownerLookup, req.Owner, req.Submitter)
	if identityStatus != 0 {
		writeProblem(w, r, identityStatus, identityProblem)
		return
	}

	result, err := h.submitter.Submit(ctx, p.Template, p.Format, openjd.SubmitOptions{
		FarmID:            req.FarmID,
		QueueID:           req.QueueID,
		Owner:             owner,
		Submitter:         submitter,
		Priority:          req.Priority,
		Project:           req.Project,
		Note:              note,
		Name:              req.Name,
		Parameters:        req.Parameters,
		MaxAttempts:       req.MaxAttempts,
		RetryDelaySeconds: req.RetryDelaySeconds,
		FailureLimit:      req.FailureLimit,

		WorkerFailureLimit:           req.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: req.WorkerFailureCooldownSeconds,
		EstimatedSeconds:             req.EstimatedSeconds,
		ProductName:                  p.Name,
		ProductVersion:               p.Version,
		DependsOn:                    req.DependsOn,
		Paused:                       req.Paused,
		Deadline:                     exprDeadlineAt(h.exprDeadline),
		Labels:                       req.Labels,
		LabelsProduct:                p.Name,
	})
	if err != nil {
		h.writeSubmitProblem(w, r, err)
		return
	}
	if h.sched != nil && !req.Paused {
		h.sched.WakeQueueForTasks(result.Job.QueueID, result.Job.FarmID, readyTaskCount(result.Tasks))
	}

	respJob := refetchDependsOn(ctx, h.store, h.logger, result.Job, req.DependsOn, "products")
	writeJSON(w, http.StatusCreated, toJobResponse(respJob))
}

// writeSubmitProblem answers a failed product submission. The wall-clock
// deadline is checked first and answers 503 (see writeExprDeadlineProblem);
// refused labels and template validation errors are the client's, and
// anything else is a logged 500.
func (h *productHandler) writeSubmitProblem(w http.ResponseWriter, r *http.Request, err error) {
	if writeExprDeadlineProblem(w, r, h.logger, err,
		"products: submit exceeded its expression deadline",
		exprDeadlineProblemDetail, h.exprDeadline) {
		return
	}
	if writeLabelProblem(w, r, err) {
		return
	}
	if isSubmitValidationError(err) {
		writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	h.logger.ErrorContext(r.Context(), "products: submit failed", slog.Any("error", err))
	writeProblem(w, r, http.StatusInternalServerError, "failed to create job")
}

// decodeProductBody decodes and validates a product create/update body. When
// nameOverride is non-empty (update), it replaces the body's name with the path
// name. It writes the error response and returns ok=false on failure.
//
// It is a method because the template it validates is client-supplied, so the
// validation is bounded by the handler's configured EXPR limits and this
// request's deadline.
func (h *productHandler) decodeProductBody(w http.ResponseWriter, r *http.Request, nameOverride string) (store.Product, bool) {
	var req createProductRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return store.Product{}, false
	}
	name := req.Name
	if nameOverride != "" {
		name = nameOverride
	}
	if name == "" {
		writeProblem(w, r, http.StatusBadRequest, "name is required")
		return store.Product{}, false
	}
	format := store.TemplateFormat(req.Format)
	if format == "" {
		format = store.TemplateFormatYAML
	}
	if format != store.TemplateFormatYAML && format != store.TemplateFormatJSON {
		writeProblem(w, r, http.StatusBadRequest, `format must be "yaml" or "json"`)
		return store.Product{}, false
	}
	if req.Template == "" {
		writeProblem(w, r, http.StatusBadRequest, "template is required")
		return store.Product{}, false
	}
	p := store.Product{
		Name: name, Title: req.Title, Description: req.Description, Readme: req.Readme,
		Category: req.Category, Version: req.Version,
		Template: req.Template, Format: format,
	}
	if !h.validateProductBody(w, r, p, format) {
		return store.Product{}, false
	}
	return p, true
}

// validateProductBody enforces the metadata length caps (checked first as the
// cheaper check) and then the OpenJD template on a
// product built from a decoded request body. It writes the problem response
// and returns false on either failure.
func (h *productHandler) validateProductBody(
	w http.ResponseWriter, r *http.Request, p store.Product, format store.TemplateFormat,
) bool {
	if err := product.ValidateMetadata(p); err != nil {
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return false
	}
	if err := product.ValidateTemplate(p.Template, format, h.templateValidateOptions()); err != nil {
		h.writeTemplateProblem(w, r, err)
		return false
	}
	return true
}
