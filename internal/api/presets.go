// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/presetlib"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/store"
)

// PresetLibrary is the subset of *presetlib.Service the preset handlers use.
// Nil (or an unconfigured library) makes every preset endpoint respond 503.
type PresetLibrary interface {
	Configured() bool
	FetchIndex(ctx context.Context, forceRefresh bool) ([]presetlib.IndexEntry, error)
	FetchDefinition(
		ctx context.Context, entry presetlib.IndexEntry, opts product.ValidateOptions,
	) (store.Product, error)
}

// presetStore is what the preset handlers read from the store: products, and
// the default labels an installed product's response carries.
type presetStore interface {
	store.ProductStore
	productLabelLister
}

type presetHandler struct {
	lib     PresetLibrary
	catalog *product.Catalog
	store   presetStore
	logger  *slog.Logger
	// exprLimits is the operator's configured EXPR budget (config
	// openjd.expr_*), and exprDeadline this route's wall-clock allowance
	// (openjd.expr_submission_deadline; zero disables it).
	//
	// A preset body is sha256-pinned against an operator-configured index, so
	// unlike POST /api/v1/products it is not client-chosen content. Both are
	// bounded anyway: POST /api/v1/presets/{name}/install is behind the same
	// permission as POST /api/v1/products (policy.ProductsManage), both end in
	// a catalog write, and policy.Can grants everything with auth off. The
	// limits are operator configuration and must be honored wherever
	// validation happens; the deadline bounds a walk that an anonymous caller
	// can trigger as often as it likes, GET /api/v1/presets/{name} included.
	exprLimits   openjd.ExprLimits
	exprDeadline time.Duration
	// serverVersion picks which version of each preset this server is offered.
	serverVersion string
}

func newPresetHandler(
	lib PresetLibrary,
	catalog *product.Catalog,
	st presetStore,
	logger *slog.Logger,
	exprLimits openjd.ExprLimits,
	exprDeadline time.Duration,
	serverVersion string,
) *presetHandler {
	return &presetHandler{
		lib: lib, catalog: catalog, store: st, logger: logger,
		exprLimits: exprLimits, exprDeadline: exprDeadline, serverVersion: serverVersion,
	}
}

// validateOptions bounds one preset definition's validation: the operator's
// EXPR budget, plus this request's share of wall-clock time taken per call via
// [exprDeadlineAt] and never stored (see [openjd.ExprLimits]' Deadline field
// for what storing one on a long-lived value does).
func (h *presetHandler) validateOptions() product.ValidateOptions {
	return product.ValidateOptions{
		EnforceLimits: true,
		ExprLimits:    h.exprLimits,
		Deadline:      exprDeadlineAt(h.exprDeadline),
	}
}

// writeDefinitionProblem reports a [PresetLibrary.FetchDefinition] failure.
//
// The wall-clock backstop is a 503 and everything else keeps this route's
// existing 422, on the same terms as every other template ingress: a deadline
// means this server gave up on a body that would validate on an idle machine,
// and reporting that as an unprocessable definition would make acceptance
// depend on machine load.
func (h *presetHandler) writeDefinitionProblem(w http.ResponseWriter, r *http.Request, err error) {
	// The detail differs from [exprDeadlineProblemDetail] because what the
	// caller asked this server to load is a preset definition, not a template
	// it supplied, so naming a template would misdescribe the thing that ran
	// out of time.
	const detail = "preset definition validation exceeded its time budget on this server; retry, " +
		"or ask the operator about openjd.expr_submission_deadline"
	if writeExprDeadlineProblem(w, r, h.logger, err,
		"presets: definition validation exceeded its expression deadline",
		detail, h.exprDeadline) {
		return
	}
	writeProblem(w, r, http.StatusUnprocessableEntity, "failed to load preset definition: "+err.Error())
}

type presetResponse struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Version     string `json:"version"`
	// Status is not_installed, installed, update_available or requires_newer.
	Status string `json:"status"`
	// MinSqiVersion is the oldest sqi release that can run this version.
	MinSqiVersion string `json:"min_sqi_version,omitempty"`
}

type presetDetailResponse struct {
	presetResponse

	Readme   string `json:"readme"`
	Template string `json:"template"`
	Format   string `json:"format"`
}

// available reports whether the preset library is wired up and configured.
func (h *presetHandler) available() bool { return h.lib != nil && h.lib.Configured() }

// installStatus reports the installation status of a preset given an index of
// installed products keyed by their OriginRef. A preset this server cannot run
// is requires_newer whether or not it is installed.
func installStatus(sel presetlib.Selection, byRef map[string]store.Product) string {
	if !sel.Eligible {
		return "requires_newer"
	}
	p, ok := byRef[sel.Entry.Name]
	if !ok {
		return "not_installed"
	}
	if p.OriginFingerprint == sel.Entry.Sha256 {
		return "installed"
	}
	return "update_available"
}

// installedByRef fetches all stored products and returns those with
// SourceInstalled keyed by their OriginRef.
func (h *presetHandler) installedByRef(ctx context.Context) (map[string]store.Product, error) {
	all, err := h.store.ListProducts(ctx)
	if err != nil {
		return nil, err
	}
	byRef := make(map[string]store.Product, len(all))
	for _, p := range all {
		if p.Source == store.SourceInstalled && p.OriginRef != "" {
			byRef[p.OriginRef] = p
		}
	}
	return byRef, nil
}

// selections picks the version of each indexed preset this server is offered.
func (h *presetHandler) selections(ctx context.Context, refresh bool) ([]presetlib.Selection, error) {
	entries, err := h.lib.FetchIndex(ctx, refresh)
	if err != nil {
		return nil, err
	}
	selected, skipped := presetlib.Select(entries, h.serverVersion)
	for _, e := range skipped {
		h.logger.WarnContext(ctx, "presets: skipped an index entry with a malformed min_sqi_version",
			slog.String("name", e.Name), slog.String("min_sqi_version", e.MinSqiVersion))
	}
	return selected, nil
}

// findEntry returns the selection with the given name, or (zero, false, nil)
// when the name is not in the index.
func (h *presetHandler) findEntry(ctx context.Context, name string) (presetlib.Selection, bool, error) {
	selected, err := h.selections(ctx, false)
	if err != nil {
		return presetlib.Selection{}, false, err
	}
	for _, sel := range selected {
		if sel.Entry.Name == name {
			return sel, true, nil
		}
	}
	return presetlib.Selection{}, false, nil
}

// listedPreset is the response for a selection, from index metadata alone.
func listedPreset(sel presetlib.Selection, byRef map[string]store.Product) presetResponse {
	e := sel.Entry
	return presetResponse{
		Name: e.Name, Title: e.Title, Description: e.Description,
		Category: e.Category, Version: e.Version, MinSqiVersion: e.MinSqiVersion,
		Status: installStatus(sel, byRef),
	}
}

func (h *presetHandler) listPresets(w http.ResponseWriter, r *http.Request) {
	if !h.available() {
		writeProblem(w, r, http.StatusServiceUnavailable, "preset library not configured")
		return
	}
	ctx := r.Context()
	selected, err := h.selections(ctx, r.URL.Query().Get("refresh") == "true")
	if err != nil {
		writeProblem(w, r, http.StatusBadGateway, "failed to fetch preset library index")
		return
	}
	byRef, err := h.installedByRef(ctx)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "failed to read installed products")
		return
	}
	out := make([]presetResponse, len(selected))
	for i, sel := range selected {
		out[i] = listedPreset(sel, byRef)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *presetHandler) getPreset(w http.ResponseWriter, r *http.Request) {
	if !h.available() {
		writeProblem(w, r, http.StatusServiceUnavailable, "preset library not configured")
		return
	}
	ctx := r.Context()
	name := nameParam(r)
	sel, ok, err := h.findEntry(ctx, name)
	if err != nil {
		writeProblem(w, r, http.StatusBadGateway, "failed to fetch preset library index")
		return
	}
	if !ok {
		writeProblem(w, r, http.StatusNotFound, "preset not found")
		return
	}
	byRef, err := h.installedByRef(ctx)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "failed to read installed products")
		return
	}
	out := presetDetailResponse{presetResponse: listedPreset(sel, byRef)}
	// A definition this server cannot run is not fetched: it may not even parse
	// here.
	if sel.Eligible {
		def, err := h.lib.FetchDefinition(ctx, sel.Entry, h.validateOptions())
		if err != nil {
			h.writeDefinitionProblem(w, r, err)
			return
		}
		out.Title, out.Description = def.Title, def.Description
		out.Category, out.Version = def.Category, def.Version
		out.Readme, out.Template, out.Format = def.Readme, def.Template, string(def.Format)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *presetHandler) installPreset(w http.ResponseWriter, r *http.Request) {
	if !h.available() {
		writeProblem(w, r, http.StatusServiceUnavailable, "preset library not configured")
		return
	}
	ctx := r.Context()
	name := nameParam(r)
	sel, ok, err := h.findEntry(ctx, name)
	if err != nil {
		writeProblem(w, r, http.StatusBadGateway, "failed to fetch preset library index")
		return
	}
	if !ok {
		writeProblem(w, r, http.StatusNotFound, "preset not found")
		return
	}
	entry := sel.Entry
	if !sel.Eligible {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf(
			"preset %q requires sqi %s or later; this server is %s",
			entry.Name, entry.MinSqiVersion, h.serverVersion,
		))
		return
	}
	def, err := h.lib.FetchDefinition(ctx, entry, h.validateOptions())
	if err != nil {
		h.writeDefinitionProblem(w, r, err)
		return
	}
	installed, created, err := h.catalog.Install(ctx, def, entry.Name, entry.Sha256)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeProblem(w, r, http.StatusConflict, "a built-in or custom product already uses that name")
			return
		}
		h.logger.ErrorContext(ctx, "presets: install failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to install preset")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, productResponseAfterWrite(ctx, h.store, h.logger, installed))
}
