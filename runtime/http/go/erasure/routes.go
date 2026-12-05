package erasure

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
)

// SubmitInput is the HTTP request body for POST /api/erasure/<root>.
type SubmitInput struct {
	RequestID      string  `json:"requestId"`
	RootID         string  `json:"rootId"`
	MediatingActor *string `json:"mediatingActor,omitempty"`
}

// ApproveInput is the HTTP request body for POST /api/erasure/<root>/{request}/approve.
type ApproveInput struct {
	InventoryDigest string `json:"inventoryDigest"`
}

// Routes exposes HTTP handlers for an @erasureOperations(Root) set (#926).
type Routes struct {
	Executor *Executor
	RootType string
	ActorID  func(r *http.Request) *string
}

// Mount registers the six operator routes below prefix (e.g. "/erasure/workspace").
func (h *Routes) Mount(r chi.Router, prefix string) {
	r.Post(prefix, h.HandleSubmit)
	r.Get(prefix+"/{request}", h.HandleStatus)
	r.Get(prefix+"/{request}/inventory", h.HandleInventory)
	r.Post(prefix+"/{request}/approve", h.HandleApprove)
	r.Post(prefix+"/{request}/abort", h.HandleAbort)
	r.Post(prefix+"/{request}/drain", h.HandleDrain)
}

func (h *Routes) actorID(r *http.Request) *string {
	if h.ActorID == nil {
		return nil
	}
	return h.ActorID(r)
}

// HandleSubmit handles POST /erasure/<root> returning 202 Accepted on submission
// or idempotent re-submission, and 409 conflict if another request is active.
func (h *Routes) HandleSubmit(w http.ResponseWriter, r *http.Request) {
	var in SubmitInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeProblem(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	if in.RequestID == "" || in.RootID == "" {
		writeProblem(w, http.StatusBadRequest, "bad_request", "requestId and rootId are required")
		return
	}
	req, _, err := h.Executor.Submit(r.Context(), in.RequestID, RootRef{RootType: h.RootType, RootID: in.RootID}, h.actorID(r), in.MediatingActor)
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, req)
}

// HandleStatus handles GET /erasure/<root>/{request}.
func (h *Routes) HandleStatus(w http.ResponseWriter, r *http.Request) {
	req, err := h.Executor.Status(r.Context(), chi.URLParam(r, "request"))
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

// HandleInventory handles GET /erasure/<root>/{request}/inventory.
func (h *Routes) HandleInventory(w http.ResponseWriter, r *http.Request) {
	inv, err := h.Executor.Inventory(r.Context(), chi.URLParam(r, "request"))
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, inv)
}

// HandleApprove handles POST /erasure/<root>/{request}/approve.
func (h *Routes) HandleApprove(w http.ResponseWriter, r *http.Request) {
	var in ApproveInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeProblem(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	if in.InventoryDigest == "" {
		writeProblem(w, http.StatusBadRequest, "bad_request", "inventoryDigest is required")
		return
	}
	req, err := h.Executor.Approve(r.Context(), chi.URLParam(r, "request"), in.InventoryDigest, h.actorID(r))
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

// HandleAbort handles POST /erasure/<root>/{request}/abort.
func (h *Routes) HandleAbort(w http.ResponseWriter, r *http.Request) {
	req, err := h.Executor.Abort(r.Context(), chi.URLParam(r, "request"))
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

// HandleDrain handles POST /erasure/<root>/{request}/drain.
func (h *Routes) HandleDrain(w http.ResponseWriter, r *http.Request) {
	res, err := h.Executor.AdvanceAll(r.Context(), chi.URLParam(r, "request"))
	if err != nil {
		writeErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res.Request)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErasureError(w http.ResponseWriter, err error) {
	ae := ToAppError(err)
	code := ae.ErrorCode
	if code == "" {
		code = ae.Code
	}
	writeProblem(w, ae.HTTPStatus(), code, ae.Message)
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": status,
		"code":   code,
		"title":  http.StatusText(status),
		"detail": detail,
	})
}

// Ensure apperror is referenced.
var _ = (*apperror.AppError)(nil)
