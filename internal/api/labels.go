// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/auth/policy"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// productLister lists the product catalog, built-in and stored products
// together.
type productLister interface {
	List(ctx context.Context) ([]store.Product, error)
}

// labelHandler serves the label definitions: GET /labels and /labels/{id}
// under jobs.read, and the writes under labels.manage.
type labelHandler struct {
	store store.Store
	// products is the catalog that product_count is counted against, so a
	// default kept for a product that no longer exists is not counted. May be
	// nil, in which case every product key with defaults is counted.
	products productLister
	// notifier pushes a labels event after each write. May be nil (no push).
	notifier ws.Notifier
	logger   *slog.Logger
}

// newLabelHandler returns a labelHandler. products and notifier may be nil.
func newLabelHandler(st store.Store, products productLister, notifier ws.Notifier, logger *slog.Logger) *labelHandler {
	return &labelHandler{store: st, products: products, notifier: notifier, logger: logger}
}

// labelResponse is a label on the wire. JobCount and ProductCount are set only
// for a caller allowed to see how labels are used (see [canSeeLabelUsage]).
type labelResponse struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Color        string `json:"color"`
	Description  string `json:"description"`
	JobCount     *int   `json:"job_count,omitempty"`
	ProductCount *int   `json:"product_count,omitempty"`
}

func toLabelResponse(l store.Label) labelResponse {
	return labelResponse{ID: l.ID, Name: l.Name, Color: l.Color, Description: l.Description}
}

// toLabelResponses converts labels without usage counts, for the labels a job
// carries and a product applies by default. It never returns nil, so an empty
// list marshals as [] rather than null.
func toLabelResponses(ls []store.Label) []labelResponse {
	out := make([]labelResponse, len(ls))
	for i, l := range ls {
		out[i] = toLabelResponse(l)
	}
	return out
}

// withUsage returns r with its counts set from u.
func withUsage(r labelResponse, u store.LabelUsage) labelResponse {
	jobs, products := u.Jobs, u.Products
	r.JobCount, r.ProductCount = &jobs, &products
	return r
}

// canSeeLabelUsage reports whether the request's principal may see how many
// jobs and products use each label: one holding labels.manage, which includes
// the anonymous superuser when auth is off. A request with no principal may
// not.
func canSeeLabelUsage(r *http.Request) bool {
	p, _ := auth.FromContext(r.Context())
	return policy.Can(p, policy.LabelsManage)
}

// labelNameProblem is the 400 detail for a name [store.ValidLabelName]
// refuses.
const labelNameProblem = "name must be 1 to 32 letters, digits, '.', '_' or '-', starting with a letter or digit"

// labelColorProblem is the 400 detail for a color [store.ValidLabelColor]
// refuses. It lists the palette.
var labelColorProblem = "color must be one of: " + strings.Join(store.LabelColors, ", ")

// validateLabelDescription checks a label description: valid UTF-8, no
// control characters, and at most [store.MaxLabelDescriptionLen] characters
// (code points). It returns the 400 detail, or "" when description is valid.
func validateLabelDescription(description string) string {
	if !utf8.ValidString(description) {
		return "description must be valid UTF-8"
	}
	if strings.ContainsFunc(description, unicode.IsControl) {
		return "description must not contain control characters"
	}
	if n := utf8.RuneCountInString(description); n > store.MaxLabelDescriptionLen {
		return fmt.Sprintf("description must be at most %d characters (got %d)", store.MaxLabelDescriptionLen, n)
	}
	return ""
}

// validateLabel returns the 400 detail for the first of l's name, color and
// description that is invalid, or "" when all three are valid.
func validateLabel(l store.Label) string {
	switch {
	case !store.ValidLabelName(l.Name):
		return labelNameProblem
	case !store.ValidLabelColor(l.Color):
		return labelColorProblem
	default:
		return validateLabelDescription(l.Description)
	}
}

// jobLabelsLimitProblem and productLabelsLimitProblem are the 400 details for
// [store.ErrTooManyLabels] on a job write and on a product's defaults.
var (
	jobLabelsLimitProblem     = fmt.Sprintf("a job may carry at most %d labels", store.MaxLabelsPerJob)
	productLabelsLimitProblem = fmt.Sprintf("a product may carry at most %d default labels", store.MaxLabelsPerJob)
)

// setLabelsRequest is the body of PUT /api/v1/jobs/{id}/labels and PUT
// /api/v1/products/{name}/labels. Labels is a pointer so that a body without
// it is refused instead of clearing the labels.
type setLabelsRequest struct {
	Labels *[]string `json:"labels"`
}

// decodeSetLabels reads a [setLabelsRequest] body and returns its label names.
// For a body that does not decode or lacks labels it writes a 400 and returns
// false.
func decodeSetLabels(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var req setLabelsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, bodyDecodeProblem(err))
		return nil, false
	}
	if req.Labels == nil {
		writeProblem(w, r, http.StatusBadRequest, "missing required field: labels")
		return nil, false
	}
	return *req.Labels, true
}

// writeLabelProblem answers a write that named labels and was refused for
// them: a 400 naming every unknown label for an [store.UnknownLabelsError],
// and a 400 with detail tooMany for [store.ErrTooManyLabels]. It reports
// whether err was one of the two; for any other error it writes nothing. A
// name that is not a valid label name cannot exist, so the store reports it
// as unknown too.
func writeLabelProblem(w http.ResponseWriter, r *http.Request, err error, tooMany string) bool {
	var unknown *store.UnknownLabelsError
	switch {
	case errors.As(err, &unknown):
		writeProblem(w, r, http.StatusBadRequest, "unknown label(s): "+strings.Join(unknown.Names, ", "))
		return true
	case errors.Is(err, store.ErrTooManyLabels):
		writeProblem(w, r, http.StatusBadRequest, tooMany)
		return true
	}
	return false
}

// jobLabelLister reads the labels jobs carry.
type jobLabelLister interface {
	ListJobLabels(ctx context.Context, jobIDs []string) (map[string][]store.Label, error)
}

// withJobLabels returns j with Labels read from the store, for a job that a
// store call returned without them ([store.Job.Labels] is filled only by
// ListJobs, SetJobLabels and CreateJobSubmission).
func withJobLabels(ctx context.Context, st jobLabelLister, j store.Job) (store.Job, error) {
	m, err := st.ListJobLabels(ctx, []string{j.ID})
	if err != nil {
		return j, err
	}
	j.Labels = m[j.ID]
	return j, nil
}

// jobResponseAfterWrite is the response to a write that stored j, with the
// labels j carries. The write has committed, so a failure to read them is
// logged rather than answered as an error, and the labels are left empty.
func jobResponseAfterWrite(ctx context.Context, st jobLabelLister, logger *slog.Logger, j store.Job) jobResponse {
	labeled, err := withJobLabels(ctx, st, j)
	if err != nil {
		logger.ErrorContext(ctx, "jobs: reading labels after a write failed",
			slog.String("id", j.ID), slog.Any("error", err))
	}
	return toJobResponse(labeled)
}

// notifyLabels pushes a labels event when n is set.
func notifyLabels(n ws.Notifier) {
	if n != nil {
		n.NotifyLabels()
	}
}

// labelUsage returns the usage of every label when the caller may see it, and
// nil when not. Products counts only products in the catalog: the store keeps
// a deleted product's defaults by name, and counting them would report a
// product that does not exist.
func (h *labelHandler) labelUsage(r *http.Request) (map[string]store.LabelUsage, error) {
	if !canSeeLabelUsage(r) {
		return nil, nil
	}
	ctx := r.Context()
	usage, err := h.store.LabelUsage(ctx)
	if err != nil || h.products == nil {
		return usage, err
	}
	products, err := h.products.List(ctx)
	if err != nil {
		return nil, err
	}
	defaults, err := productDefaultLabels(ctx, h.store, products...)
	if err != nil {
		return nil, err
	}
	counted := make(map[string]int, len(usage))
	for _, labels := range defaults {
		for _, l := range labels {
			counted[l.ID]++
		}
	}
	for id, u := range usage {
		u.Products = counted[id]
		usage[id] = u
	}
	return usage, nil
}

// listLabels serves GET /api/v1/labels: every label, with usage counts for a
// caller allowed to see them.
func (h *labelHandler) listLabels(w http.ResponseWriter, r *http.Request) {
	labels, err := h.store.ListLabels(r.Context())
	if err != nil {
		h.logger.ErrorContext(r.Context(), "labels: list failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to list labels")
		return
	}
	usage, err := h.labelUsage(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "labels: usage failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to list labels")
		return
	}
	out := toLabelResponses(labels)
	if usage != nil {
		for i := range out {
			out[i] = withUsage(out[i], usage[out[i].ID])
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// getLabel serves GET /api/v1/labels/{id}, with usage counts for a caller
// allowed to see them.
func (h *labelHandler) getLabel(w http.ResponseWriter, r *http.Request) {
	l, err := h.store.GetLabel(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeStoreProblem(w, r, err, "failed to get label")
		return
	}
	usage, err := h.labelUsage(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "labels: usage failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to get label")
		return
	}
	out := toLabelResponse(l)
	if usage != nil {
		out = withUsage(out, usage[l.ID])
	}
	writeJSON(w, http.StatusOK, out)
}

// createLabelRequest is the body of POST /api/v1/labels.
type createLabelRequest struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

// createLabel serves POST /api/v1/labels.
func (h *labelHandler) createLabel(w http.ResponseWriter, r *http.Request) {
	var req createLabelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	l := store.Label{Name: req.Name, Color: req.Color, Description: req.Description}
	if problem := validateLabel(l); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}
	created, err := h.store.CreateLabel(r.Context(), l)
	if err != nil {
		h.writeStoreProblem(w, r, err, "failed to create label")
		return
	}
	notifyLabels(h.notifier)
	writeJSON(w, http.StatusCreated, toLabelResponse(created))
}

// updateLabelRequest is the body of PATCH /api/v1/labels/{id}. An absent
// field is left unchanged.
type updateLabelRequest struct {
	Name        *string `json:"name"`
	Color       *string `json:"color"`
	Description *string `json:"description"`
}

// updateLabel serves PATCH /api/v1/labels/{id}.
func (h *labelHandler) updateLabel(w http.ResponseWriter, r *http.Request) {
	var req updateLabelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	l, err := h.store.GetLabel(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeStoreProblem(w, r, err, "failed to update label")
		return
	}
	if req.Name != nil {
		l.Name = *req.Name
	}
	if req.Color != nil {
		l.Color = *req.Color
	}
	if req.Description != nil {
		l.Description = *req.Description
	}
	if problem := validateLabel(l); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}
	updated, err := h.store.UpdateLabel(r.Context(), l)
	if err != nil {
		h.writeStoreProblem(w, r, err, "failed to update label")
		return
	}
	notifyLabels(h.notifier)
	writeJSON(w, http.StatusOK, toLabelResponse(updated))
}

// deleteLabel serves DELETE /api/v1/labels/{id}. The label leaves every job
// and product that carries it.
func (h *labelHandler) deleteLabel(w http.ResponseWriter, r *http.Request) {
	if err := h.store.DeleteLabel(r.Context(), chi.URLParam(r, "id")); err != nil {
		h.writeStoreProblem(w, r, err, "failed to delete label")
		return
	}
	notifyLabels(h.notifier)
	w.WriteHeader(http.StatusNoContent)
}

// writeStoreProblem answers a label store error: 404 for [store.ErrNotFound],
// 409 for [store.ErrConflict] (a name another label has, ignoring case), and
// otherwise a logged 500 with detail fallback.
func (h *labelHandler) writeStoreProblem(w http.ResponseWriter, r *http.Request, err error, fallback string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "label not found")
	case errors.Is(err, store.ErrConflict):
		writeProblem(w, r, http.StatusConflict, "a label with that name already exists")
	default:
		h.logger.ErrorContext(r.Context(), "labels: "+fallback, slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, fallback)
	}
}

// productLabelLister reads products' default labels.
type productLabelLister interface {
	ListProductLabels(ctx context.Context, productNames []string) (map[string][]store.Label, error)
}

// productDefaultLabels returns the default labels of each of products, keyed
// by [store.ProductLabelKey], in one store call.
func productDefaultLabels(ctx context.Context, st productLabelLister, products ...store.Product) (map[string][]store.Label, error) {
	names := make([]string, len(products))
	for i, p := range products {
		names[i] = p.Name
	}
	return st.ListProductLabels(ctx, names)
}

// productResponseAfterWrite is the response to a write that stored p. The
// write has committed, so a failure to read p's default labels is logged
// rather than answered as an error, and the labels are left empty.
func productResponseAfterWrite(ctx context.Context, st productLabelLister, logger *slog.Logger, p store.Product) productResponse {
	defaults, err := productDefaultLabels(ctx, st, p)
	if err != nil {
		logger.ErrorContext(ctx, "products: reading default labels after a write failed",
			slog.String("product", p.Name), slog.Any("error", err))
	}
	return toProductResponse(p, defaults[store.ProductLabelKey(p.Name)])
}
