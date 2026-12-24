package erasure

import (
	"context"
	"errors"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// Operations runs one root's @erasureOperations set (#926) for the routes
// that serve it, generated or [Routes]'. An id it takes is a UUID in either
// form, the base62 a request holds or the hyphenated one a database does; an
// id it answers is the store's. A request of another root is no request of
// this set: its operations' callers may hold a permission that does not
// reach that root.
type Operations struct {
	Executor *Executor
	RootType string
}

// Submit submits the erasure of the root in names, or answers the request
// already submitted by its id. actor is who asks, their id as the request's
// principal holds it: kept when it is a UUID, as the column that names them
// is one.
func (o Operations) Submit(ctx context.Context, in SubmitInput, actor string) (Request, error) {
	requestID, rootID := rowrefs.UUIDToDB(in.RequestID), rowrefs.UUIDToDB(in.RootID)
	if requestID == "" || rootID == "" {
		return Request{}, badRequest("requestId and rootId are required, each a UUID")
	}
	var mediating *string
	if in.MediatingActor != nil {
		if mediating = uuidOrNil(*in.MediatingActor); mediating == nil {
			return Request{}, badRequest("mediatingActor is a UUID")
		}
	}
	req, _, err := o.Executor.Submit(ctx, requestID, RootRef{RootType: o.RootType, RootID: rootID}, uuidOrNil(actor), mediating)
	return answered(req, err)
}

// Status is a request's state.
func (o Operations) Status(ctx context.Context, request string) (Request, error) {
	return answered(o.request(ctx, request))
}

// Inventory is a request's frozen manifest.
func (o Operations) Inventory(ctx context.Context, request string) (Inventory, error) {
	req, err := o.request(ctx, request)
	if err != nil {
		return Inventory{}, ToAppError(err)
	}
	inventory, err := o.Executor.Inventory(ctx, req.ID)
	return answered(inventory, err)
}

// Approve approves the inventory digest names, as actor.
func (o Operations) Approve(ctx context.Context, request string, in ApproveInput, actor string) (Request, error) {
	if in.InventoryDigest == "" {
		return Request{}, badRequest("inventoryDigest is required")
	}
	req, err := o.request(ctx, request)
	if err != nil {
		return Request{}, ToAppError(err)
	}
	return answered(o.Executor.Approve(ctx, req.ID, in.InventoryDigest, uuidOrNil(actor)))
}

// Abort aborts a request that has not drained.
func (o Operations) Abort(ctx context.Context, request string) (Request, error) {
	req, err := o.request(ctx, request)
	if err != nil {
		return Request{}, ToAppError(err)
	}
	return answered(o.Executor.Abort(ctx, req.ID))
}

// Drain advances a request as far as it can go.
func (o Operations) Drain(ctx context.Context, request string) (Request, error) {
	req, err := o.request(ctx, request)
	if err != nil {
		return Request{}, ToAppError(err)
	}
	result, err := o.Executor.AdvanceAll(ctx, req.ID)
	return answered(result.Request, err)
}

// request reads the request an id names, ErrNotFound for one of another root.
func (o Operations) request(ctx context.Context, id string) (Request, error) {
	key := rowrefs.UUIDToDB(id)
	if key == "" {
		return Request{}, ErrNotFound
	}
	req, err := o.Executor.Status(ctx, key)
	if err != nil {
		return Request{}, err
	}
	if req.RootType != o.RootType {
		return Request{}, ErrNotFound
	}
	return req, nil
}

// answered is value, or err as the problem its route answers.
func answered[T any](value T, err error) (T, error) {
	if err != nil {
		var zero T
		return zero, ToAppError(err)
	}
	return value, nil
}

func uuidOrNil(id string) *string {
	if key := rowrefs.UUIDToDB(id); key != "" {
		return &key
	}
	return nil
}

func badRequest(message string) error {
	return &apperror.AppError{Code: apperror.ErrCodeBadRequest, ErrorCode: "bad_request", Message: message, Err: errors.New("erasure: " + message)}
}
