package erasure

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/response"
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

func (h *Routes) operations() Operations {
	return Operations{Executor: h.Executor, RootType: h.RootType}
}

func (h *Routes) actorID(r *http.Request) string {
	if h.ActorID == nil {
		return ""
	}
	if id := h.ActorID(r); id != nil {
		return *id
	}
	return ""
}

// HandleSubmit handles POST /erasure/<root> returning 202 Accepted on submission
// or idempotent re-submission, and 409 conflict if another request is active.
func (h *Routes) HandleSubmit(w http.ResponseWriter, r *http.Request) {
	var in SubmitInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeProblem(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	req, err := h.operations().Submit(r.Context(), in, h.actorID(r))
	writeAnswer(w, http.StatusAccepted, req, err)
}

// HandleStatus handles GET /erasure/<root>/{request}.
func (h *Routes) HandleStatus(w http.ResponseWriter, r *http.Request) {
	req, err := h.operations().Status(r.Context(), chi.URLParam(r, "request"))
	writeAnswer(w, http.StatusOK, req, err)
}

// HandleInventory handles GET /erasure/<root>/{request}/inventory.
func (h *Routes) HandleInventory(w http.ResponseWriter, r *http.Request) {
	inv, err := h.operations().Inventory(r.Context(), chi.URLParam(r, "request"))
	writeAnswer(w, http.StatusOK, inv, err)
}

// HandleApprove handles POST /erasure/<root>/{request}/approve.
func (h *Routes) HandleApprove(w http.ResponseWriter, r *http.Request) {
	var in ApproveInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeProblem(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	req, err := h.operations().Approve(r.Context(), chi.URLParam(r, "request"), in, h.actorID(r))
	writeAnswer(w, http.StatusOK, req, err)
}

// HandleAbort handles POST /erasure/<root>/{request}/abort.
func (h *Routes) HandleAbort(w http.ResponseWriter, r *http.Request) {
	req, err := h.operations().Abort(r.Context(), chi.URLParam(r, "request"))
	writeAnswer(w, http.StatusOK, req, err)
}

// HandleDrain handles POST /erasure/<root>/{request}/drain.
func (h *Routes) HandleDrain(w http.ResponseWriter, r *http.Request) {
	req, err := h.operations().Drain(r.Context(), chi.URLParam(r, "request"))
	writeAnswer(w, http.StatusOK, req, err)
}

func writeAnswer(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		writeErasureError(w, err)
		return
	}
	response.JSON(w, status, v)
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
	response.WriteProblem(w, status, "application/problem+json", code, map[string]any{
		"status": status,
		"code":   code,
		"title":  http.StatusText(status),
		"detail": detail,
	})
}
