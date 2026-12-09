// Copyright 2026 Andy Lo-A-Foe
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/loafoe/mt-mcp-proxy/internal/auth"
	"github.com/loafoe/mt-mcp-proxy/internal/config"
	"github.com/loafoe/mt-mcp-proxy/internal/observability"
	"github.com/loafoe/mt-mcp-proxy/internal/registry"
	"github.com/loafoe/mt-mcp-proxy/internal/session"
	"go.opentelemetry.io/otel/attribute"
)

// listInstancesTool is the synthetic tool name for tenant discovery.
const listInstancesTool = "list_instances"

// tenantArg is the synthetic argument injected for multi-tenant callers.
const tenantArg = "tenant"

// Handler is the proxy's MCP endpoint. It is an MCP server toward the client and
// an MCP client toward backends. It answers initialize itself, serves a cached
// tools/list with a per-caller transform, and routes tools/call to the tenant's
// backend over a lazily-opened backend session.
type Handler struct {
	Verifier auth.Verifier
	Registry *registry.Registry
	Sessions *session.Store
	Catalog  *Catalogs
	Logger   *slog.Logger
	// Obs records metrics and traces. Nil-safe: all recording is skipped when nil.
	Obs *observability.Observability

	ServerCfg config.ServerConfig
	AuthCfg   config.AuthConfig

	// clientFor builds a backend client; overridable in tests.
	clientFor func(*registry.Backend) *backendClient
}

// NewHandler wires a Handler with sane defaults.
func NewHandler(v auth.Verifier, reg *registry.Registry, store *session.Store, cat *Catalogs, logger *slog.Logger, obs *observability.Observability, serverCfg config.ServerConfig, authCfg config.AuthConfig) *Handler {
	return &Handler{
		Verifier:  v,
		Registry:  reg,
		Sessions:  store,
		Catalog:   cat,
		Logger:    logger,
		Obs:       obs,
		ServerCfg: serverCfg,
		AuthCfg:   authCfg,
		clientFor: newBackendClient,
	}
}

func (h *Handler) backendClient(b *registry.Backend) *backendClient {
	c := newBackendClient(b)
	if h.clientFor != nil {
		c = h.clientFor(b)
	}
	// Give the client the proxy tracer so downstream calls are traced and the
	// trace context is propagated to the backend. Only override when Obs is set
	// so a test-supplied clientFor can install its own tracer.
	if h.Obs != nil {
		c.tracer = h.Obs.Tracer()
	}
	return c
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		h.handleDelete(w, r)
		return
	case http.MethodGet:
		// A client may open a listen stream. v1 does not multiplex
		// backend-initiated streams; accept and hold without backend fan-in.
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodPost:
		// handled below
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeRPCError(w, nil, -32700, "failed to read request body")
		return
	}
	var req jsonRPCRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}

	// 2026-07-28: when every backend is stateless, the proxy itself speaks the
	// stateless revision toward its own callers too — stamp every response with
	// the header so a stateless-aware client can confirm it without calling
	// initialize first.
	if h.Registry.AllStateless() {
		w.Header().Set(mcpProtocolVersionHeader, config.ProtocolVersionStateless)
	}

	switch req.Method {
	case "initialize":
		h.handleInitialize(w, r, &req)
	case "notifications/initialized":
		// Client handshake completion; proxy-local, nothing downstream.
		w.WriteHeader(http.StatusAccepted)
	case "server/discover":
		h.handleDiscover(w, &req)
	case "tools/list":
		h.handleToolsList(w, r, &req)
	case "tools/call":
		h.handleToolsCall(w, r, &req)
	case "ping":
		w.Header().Set("Content-Type", "application/json")
		_ = writeJSONRPCResult(w, req.ID, h.statelessize(map[string]any{}))
	default:
		// Unknown method: the proxy is the MCP server, so respond rather than
		// blindly forwarding (we don't know which backend it belongs to).
		if req.isNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPCError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

// statelessize adds "resultType": "complete" — required on every Result
// under the 2026-07-28 revision (SEP-2575; verified against
// modelcontextprotocol/python-sdk's mcp_types package, which rejects any
// missing "resultType" with a pydantic ValidationError) — but only when the
// deployment is client-facing stateless: a legacy (2025-03-26) client's
// result models don't expect the field, and while its presence is harmless
// there (extra fields are ignored), omitting it for a legacy caller keeps
// the response shape minimal and expected.
func (h *Handler) statelessize(result map[string]any) map[string]any {
	if h.Registry.AllStateless() {
		result["resultType"] = "complete"
	}
	return result
}

// serverInfoResult is the capability info the proxy advertises as an MCP
// server for the legacy "initialize" RPC — NOT "server/discover" (see
// discoverResult; the two have different required result shapes under
// SEP-2575). The advertised protocolVersion tracks whether every backend is
// stateless: the proxy can only be stateless toward its own callers when it
// never needs a client-facing session to key a stateful backend session off
// of.
func (h *Handler) serverInfoResult() map[string]any {
	protocolVersion := config.ProtocolVersionStateful
	if h.Registry.AllStateless() {
		protocolVersion = config.ProtocolVersionStateless
	}
	return map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "mt-mcp-proxy", "version": "0"},
	}
}

// handleInitialize answers as the proxy itself. No JWT is required (discovery
// is decoupled from auth).
//
// When every backend is stateless (config.ProtocolVersionStateless), the proxy
// never mints a proxySID or sets Mcp-Session-Id: per the 2026-07-28 revision,
// every subsequent request is self-contained, so there is nothing to key a
// client-facing session on (tools/list and tools/call already do not require
// one — see routeToBackend). Initialize itself becomes optional in this mode;
// the proxy still answers it for clients that call it out of habit.
func (h *Handler) handleInitialize(w http.ResponseWriter, r *http.Request, req *jsonRPCRequest) {
	result := h.serverInfoResult()
	w.Header().Set("Content-Type", "application/json")
	if h.Registry.AllStateless() {
		_ = writeJSONRPCResult(w, req.ID, result)
		return
	}
	sess := h.Sessions.Mint()
	h.Obs.RecordSession(r.Context())
	w.Header().Set(mcpSessionHeader, sess.ID)
	_ = writeJSONRPCResult(w, req.ID, result)
}

// discoverResult is the DiscoverResult shape for the 2026-07-28 "server/discover"
// RPC (SEP-2575) — NOT the same shape as initialize's result. The real spec's
// DiscoverResult has no protocolVersion/serverInfo fields at all: it requires
// cacheScope, capabilities, resultType, supportedVersions, and ttlMs instead
// (verified against modelcontextprotocol/python-sdk's mcp_types package,
// which rejects a response missing any of the four required fields with a
// pydantic ValidationError — a real client, e.g. hermes-agent, hits this).
func (h *Handler) discoverResult() map[string]any {
	version := config.ProtocolVersionStateful
	if h.Registry.AllStateless() {
		version = config.ProtocolVersionStateless
	}
	return map[string]any{
		// "public": this capability info is not caller/tenant-specific.
		"cacheScope":        "public",
		"capabilities":      map[string]any{"tools": map[string]any{"listChanged": false}},
		"resultType":        "complete",
		"supportedVersions": []string{version},
		// 0: always re-fetch: which version this proxy speaks can change on redeploy.
		"ttlMs": 0,
	}
}

// handleDiscover answers the optional 2026-07-28 "server/discover" RPC, with
// no session side effect. It lets a stateless-aware client learn the proxy's
// capabilities upfront without running the (now optional) initialize
// handshake.
func (h *Handler) handleDiscover(w http.ResponseWriter, req *jsonRPCRequest) {
	w.Header().Set("Content-Type", "application/json")
	_ = writeJSONRPCResult(w, req.ID, h.discoverResult())
}

// handleToolsList serves the union of the caller's tenants' catalogs. Each
// tenant's catalog is what the backend lists for that tenant's credential and
// headers, so a caller only sees tools at least one of their tenants can run.
//
// Tenant selector, per tool:
//   - one authorized tenant: clean passthrough, no selector;
//   - several: an enum of just the tenants that have the tool — required when
//     more than one has it, optional when only one does (tools/call then picks
//     it automatically);
//   - no/invalid JWT (discovery): every tenant's tools with an optional
//     free-form selector.
func (h *Handler) handleToolsList(w http.ResponseWriter, r *http.Request, req *jsonRPCRequest) {
	var authorized []*registry.Tenant
	if groups, err := h.Verifier.Groups(r); err == nil {
		authorized = h.Registry.AuthorizedTenants(groups)
	}
	discovery := len(authorized) == 0
	tenants := authorized
	if discovery {
		tenants = h.Registry.Tenants()
		sort.Slice(tenants, func(i, j int) bool { return tenants[i].ID < tenants[j].ID })
	}

	views, err := h.Catalog.toolsFor(r.Context(), tenants)
	if err != nil {
		h.Logger.Error("catalog fetch failed", "err", err)
		writeRPCError(w, req.ID, -32603, "failed to load tool catalog")
		return
	}

	// Union by tool name, in first-seen order; the first tenant's definition
	// wins when two tenants describe the same tool differently.
	var order []string
	defs := map[string]rawTool{}
	having := map[string][]*registry.Tenant{}
	for _, v := range views {
		for _, t := range v.tools {
			name := toolName(t)
			if _, seen := defs[name]; !seen {
				order = append(order, name)
				defs[name] = t
			}
			having[name] = append(having[name], v.tenant)
		}
	}

	// Copy each tool so per-caller mutation does not corrupt the cache.
	out := make([]rawTool, 0, len(order)+1)
	for _, name := range order {
		t := cloneTool(defs[name])
		switch {
		case discovery:
			injectTenantArg(t, tenantSchema(nil, false), false)
		case len(authorized) >= 2:
			ts := having[name]
			injectTenantArg(t, tenantSchema(ts, len(ts) >= 2), len(ts) >= 2)
		}
		out = append(out, t)
	}

	out = append(out, listInstancesToolDef())

	result := map[string]any{"tools": out}
	if h.Registry.AllStateless() {
		// ListToolsResult (SEP-2575) requires cacheScope/resultType/ttlMs.
		// "private": the tenant selector shape above varies by caller identity
		// (the JWT's authorized tenants), so this response must not be shared
		// across authorization contexts by an intermediary cache. ttlMs: 0 —
		// always re-fetch, since a caller's authorized tenants can change.
		result["cacheScope"] = "private"
		result["resultType"] = "complete"
		result["ttlMs"] = 0
	}
	w.Header().Set("Content-Type", "application/json")
	_ = writeJSONRPCResult(w, req.ID, result)
}

// handleToolsCall handles the local list_instances tool and tenant
// routing for stock tools. It opens a span over the operation and records the
// operation-duration/count metrics with the resolved tenant/backend and an
// error.type derived from the outcome.
func (h *Handler) handleToolsCall(w http.ResponseWriter, r *http.Request, req *jsonRPCRequest) {
	ctx, span := h.Obs.Tracer().Start(r.Context(), "mcp.tools/call")
	defer span.End()
	r = r.WithContext(ctx)

	start := time.Now()
	out := observability.ToolCallAttrs{Method: "tools/call"}
	defer func() {
		h.Obs.RecordToolCall(ctx, out, time.Since(start).Seconds())
	}()

	groups, err := h.Verifier.Groups(r)
	if err != nil {
		if errors.Is(err, auth.ErrInsufficientScope) {
			out.ErrorType = "insufficient_scope"
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer error="insufficient_scope", scope="%s", resource_metadata="%s", error_description="insufficient scope"`,
				strings.Join(h.AuthCfg.ScopesSupported, " "),
				h.metadataURL(r),
			))
			writeHTTPError(w, http.StatusForbidden, req.ID, -32001, "forbidden: insufficient scope")
			return
		}
		if errors.Is(err, auth.ErrUnauthorized) {
			out.ErrorType = "unauthorized"
			authHeader := fmt.Sprintf(`Bearer resource_metadata="%s"`, h.metadataURL(r))
			if len(h.AuthCfg.ScopesSupported) > 0 {
				authHeader = fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, h.metadataURL(r), strings.Join(h.AuthCfg.ScopesSupported, " "))
			}
			w.Header().Set("WWW-Authenticate", authHeader)
			writeHTTPError(w, http.StatusUnauthorized, req.ID, -32001, "unauthorized: a valid token is required for tool calls")
			return
		}
		out.ErrorType = "auth_error"
		h.Logger.Error("auth error", "err", err)
		writeHTTPError(w, http.StatusInternalServerError, req.ID, -32603, "internal error")
		return
	}

	var params toolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		out.ErrorType = "invalid_params"
		writeRPCError(w, req.ID, -32602, "invalid tools/call params")
		return
	}
	out.Tool = params.Name
	span.SetAttributes(attribute.String("mcp.tool.name", params.Name))

	authorized := h.Registry.AuthorizedTenants(groups)

	// Local tool: list_instances.
	if params.Name == listInstancesTool {
		h.writeInstances(w, req.ID, authorized)
		return
	}

	// Resolve the target tenant.
	tenant, errResult := h.selectTenant(params.Name, params.Arguments, groups, authorized)
	if errResult != "" {
		out.ErrorType = "tenant_selection"
		w.Header().Set("Content-Type", "application/json")
		_ = writeJSONRPCResult(w, req.ID, h.statelessize(toolResultText(errResult, true)))
		return
	}
	out.TenantID = tenant.ID
	out.Backend = tenant.Backend.Name
	span.SetAttributes(
		attribute.String("mcp.tenant.id", tenant.ID),
		attribute.String("mcp.backend.name", tenant.Backend.Name),
	)

	// Strip the synthetic tenant argument before forwarding.
	cleanParams, err := stripTenantArg(req.Params)
	if err != nil {
		out.ErrorType = "invalid_params"
		writeRPCError(w, req.ID, -32602, "invalid arguments")
		return
	}
	forwardReq := jsonRPCRequest{JSONRPC: "2.0", Method: "tools/call", Params: cleanParams, ID: req.ID}
	forwardBytes, _ := json.Marshal(forwardReq)

	paramHeaders := h.paramHeadersForCall(tenant, params.Name, params.Arguments)
	if !h.routeToBackend(w, r, req.ID, tenant, forwardBytes, params.Name, paramHeaders) {
		out.ErrorType = "backend_error"
	}
}

// WarmCatalog fetches and caches the tool catalog once. paramHeadersForCall
// deliberately only ever reads whatever is already cached (never fetching as
// a tools/call side effect — see its own doc comment), so on a freshly
// started process the cache is cold until something warms it. A real MCP
// client does not reliably re-issue tools/list against a brand new pod: it
// may already hold the tool list from a long-lived session/cache predating
// the restart and go straight to tools/call. That gap caused a live
// incident (2026-09-23 08:04 UTC): a proxy pod restarted at 07:29, nothing
// ever called tools/list against it, and the first real tools/call 34
// minutes later silently got no SEP-2243 headers and failed against
// github-mcp-server's enforcement. Callers (main.go) should call this once
// at startup, before accepting traffic, and retry on failure until it
// succeeds — the catalog's own TTL/staleness handling takes over after the
// first successful fetch.
func (h *Handler) WarmCatalog(ctx context.Context) error {
	return h.Catalog.warm(ctx)
}

// paramHeadersForCall looks up toolName in the selected tenant's cached
// catalog and, per SEP-2243, projects any "x-mcp-header"-annotated input
// properties present in args onto the Mcp-Param-* headers a conformant MCP
// client would have sent. Deliberately reads whatever is already cached rather
// than fetching: forcing a fetch here would make every tools/call a hidden
// network call, even when the client never called tools/list. Returns nil
// when nothing is cached yet, the tool is unknown, or it has no annotated
// properties — the call still proceeds, just without the headers, same as it
// always has for backends that don't need them.
func (h *Handler) paramHeadersForCall(tenant *registry.Tenant, toolName string, args json.RawMessage) map[string]string {
	tool, found, _ := h.Catalog.cachedTool(tenant.ID, toolName)
	if !found {
		return nil
	}
	return paramHeadersForTool(tool, args)
}

// selectTenant picks the tenant for a call to toolName. Returns an error
// message (to be sent as an isError tool result) or a tenant.
//
// Tool availability comes from each tenant's cached catalog. A tenant whose
// catalog has not been fetched yet counts as "may have it", so a cold cache
// never blocks a call the backend would have accepted.
func (h *Handler) selectTenant(toolName string, args json.RawMessage, groups []string, authorized []*registry.Tenant) (*registry.Tenant, string) {
	explicit := extractTenantArg(args)

	if explicit != "" {
		tenant, err := h.Registry.ResolveTenant(explicit)
		if err != nil {
			return nil, fmt.Sprintf("unknown tenant %q; choose one of: %s", explicit, tenantList(authorized))
		}
		if !registry.IsAuthorized(tenant, groups) {
			return nil, fmt.Sprintf("not authorized for tenant %q; choose one of: %s", explicit, tenantList(authorized))
		}
		if msg := h.unavailable(toolName, tenant, authorized); msg != "" {
			return nil, msg
		}
		return tenant, ""
	}

	switch len(authorized) {
	case 0:
		return nil, "no instances are authorized for your token"
	case 1:
		if msg := h.unavailable(toolName, authorized[0], authorized); msg != "" {
			return nil, msg
		}
		return authorized[0], ""
	}

	candidates := h.tenantsWithTool(toolName, authorized)
	switch len(candidates) {
	case 0:
		return nil, fmt.Sprintf("tool %q is not available on any of your instances: %s", toolName, tenantList(authorized))
	case 1:
		return candidates[0], ""
	default:
		return nil, fmt.Sprintf("multiple instances available; pass the %q argument, one of: %s", tenantArg, tenantList(candidates))
	}
}

// tenantsWithTool returns the tenants among candidates that have (or, with a
// cold catalog, may have) toolName.
func (h *Handler) tenantsWithTool(toolName string, candidates []*registry.Tenant) []*registry.Tenant {
	var out []*registry.Tenant
	for _, t := range candidates {
		if _, found, known := h.Catalog.cachedTool(t.ID, toolName); found || !known {
			out = append(out, t)
		}
	}
	return out
}

// unavailable returns an error message when tenant's cached catalog is known
// not to contain toolName, naming the caller's tenants that do have it.
func (h *Handler) unavailable(toolName string, tenant *registry.Tenant, authorized []*registry.Tenant) string {
	if _, found, known := h.Catalog.cachedTool(tenant.ID, toolName); found || !known {
		return ""
	}
	msg := fmt.Sprintf("tool %q is not available for tenant %q", toolName, tenant.ID)
	var others []*registry.Tenant
	for _, t := range h.tenantsWithTool(toolName, authorized) {
		if t.ID != tenant.ID {
			others = append(others, t)
		}
	}
	if len(others) > 0 {
		msg += "; it is available on: " + tenantList(others)
	}
	return msg
}

// routeToBackend forwards a prepared tools/call to the tenant's backend,
// applying per-request tenant headers. It reports whether the call succeeded
// (false on any backend/session failure). toolName drives the stateless
// Mcp-Name routing header.
//
// Stateless backends (config.ProtocolVersionStateless) skip the client-facing
// proxySID lookup and the lazily-opened backend session entirely: every
// request is self-contained, so there is nothing to key a backend session on.
//
// paramHeaders carries the SEP-2243 Mcp-Param-* projection computed by
// paramHeadersForCall; it is merged with the tenant's static config headers
// before every backend call.
func (h *Handler) routeToBackend(w http.ResponseWriter, r *http.Request, id json.RawMessage, tenant *registry.Tenant, forwardBytes []byte, toolName string, paramHeaders map[string]string) bool {
	client := h.backendClient(tenant.Backend)
	cred := tenant.EffectiveCredential()
	headers := mergeHeaders(tenant.Headers, paramHeaders)

	if tenant.Backend.Stateless() {
		respBytes, err := client.callTool(r.Context(), "", cred, forwardBytes, headers, toolName)
		if err != nil {
			h.Logger.Error("backend tools/call failed", "backend", tenant.Backend.Name, "err", err)
			writeRPCError(w, id, -32003, "backend call failed")
			return false
		}
		h.Logger.Debug("routed tool call (stateless)", "tenant", tenant.ID, "backend", tenant.Backend.Name)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
		return true
	}

	proxySID := r.Header.Get(mcpSessionHeader)
	sess, ok := h.Sessions.Get(proxySID)
	if !ok {
		writeRPCError(w, id, -32000, "session not found; call initialize first")
		return false
	}

	// Key the backend session by tenant ID, not backend name: each tenant carries
	// its own downstream credential, so two tenants sharing a backend must not
	// share a session initialized with one tenant's credential.
	backendSID, have := sess.BackendSID(tenant.ID)
	if !have {
		// Lazily open a backend MCP session for this tenant, authenticated with
		// the tenant's effective credential.
		sid, _, err := client.initialize(r.Context(), defaultInitParams, cred)
		if err != nil {
			h.Logger.Error("backend initialize failed", "backend", tenant.Backend.Name, "err", err)
			writeRPCError(w, id, -32002, "failed to open backend session")
			return false
		}
		if sid != "" {
			client.notifyInitialized(r.Context(), sid, cred)
		}
		backendSID = sid
		h.Sessions.SetBackendSID(proxySID, tenant.ID, backendSID)
	}

	respBytes, err := client.callTool(r.Context(), backendSID, cred, forwardBytes, headers, toolName)
	if err != nil {
		h.Logger.Error("backend tools/call failed", "backend", tenant.Backend.Name, "err", err)
		writeRPCError(w, id, -32003, "backend call failed")
		return false
	}

	h.Logger.Debug("routed tool call", "tenant", tenant.ID, "backend", tenant.Backend.Name)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(respBytes)
	return true
}

// handleDelete tears down the proxySID and its backend sessions. When every
// backend is stateless there is no client-facing session to tear down (see
// handleInitialize): DELETE is a no-op.
func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if h.Registry.AllStateless() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	proxySID := r.Header.Get(mcpSessionHeader)
	if sess, ok := h.Sessions.Delete(proxySID); ok {
		// Backend sessions are keyed by tenant ID (see routeToBackend). Tear down
		// each tenant's downstream session with that tenant's credential.
		for _, t := range h.Registry.Tenants() {
			if bsid, have := sess.BackendSID(t.ID); have && bsid != "" {
				go h.teardownBackend(t, bsid)
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) teardownBackend(t *registry.Tenant, backendSID string) {
	client := h.backendClient(t.Backend)
	req, err := http.NewRequest(http.MethodDelete, t.Backend.URL.String(), nil)
	if err != nil {
		return
	}
	req.Header.Set(mcpSessionHeader, backendSID)
	client.applyAuth(req, t.EffectiveCredential(), nil)
	if resp, err := client.http.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

func (h *Handler) writeInstances(w http.ResponseWriter, id json.RawMessage, tenants []*registry.Tenant) {
	var sb strings.Builder
	if len(tenants) == 0 {
		sb.WriteString("You are not authorized to access any instances.")
	} else {
		sb.WriteString("You are authorized to access the following instances (tenants):\n")
		for _, t := range tenants {
			fmt.Fprintf(&sb, "- %s (authorized via groups: %s)\n", t.ID, strings.Join(t.Groups, ", "))
			// A tenant id names one thing, but its backend may actually be a
			// shared sink for several (e.g. a Grafana instance named after
			// one cluster that also holds OTLP-shipped telemetry for
			// others) — surface that distinction explicitly rather than
			// leaving the agent to infer scope from the id alone.
			if t.Description != "" {
				fmt.Fprintf(&sb, "  %s\n", t.Description)
			}
			if len(t.ServesClusters) > 0 {
				fmt.Fprintf(&sb, "  serves_clusters: %s\n", strings.Join(t.ServesClusters, ", "))
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = writeJSONRPCResult(w, id, h.statelessize(toolResultText(sb.String(), false)))
}

func tenantList(tenants []*registry.Tenant) string {
	ids := make([]string, 0, len(tenants))
	for _, t := range tenants {
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(jsonRPCErrorBytes(id, code, msg))
}
