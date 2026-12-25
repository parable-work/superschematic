package erasure_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/http/go/erasure"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// Operations takes a UUID in either form, keeps an actor whose id is one,
// and knows no request of another root (#926).
func TestOperationsConvertIdsAndKeepToTheirRoot(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()
	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	person := workspaceRootConfig(2, erasure.ApprovalRequired)
	person.RootType = "Person"
	exec := erasure.NewExecutor(store, []erasure.RootConfig{workspaceRootConfig(2, erasure.ApprovalRequired), person})
	workspaces, people := erasure.Operations{Executor: exec, RootType: "Workspace"}, erasure.Operations{Executor: exec, RootType: "Person"}

	request, root, actor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	short := rowrefs.UUIDFromDB
	submitted, err := workspaces.Submit(ctx, erasure.SubmitInput{RequestID: short(request), RootID: short(root)}, short(actor))
	if err != nil || submitted.ID != request || submitted.RootID != root || submitted.RequestedBy == nil || *submitted.RequestedBy != actor {
		t.Fatalf("Submit = %+v, %v", submitted, err)
	}
	for _, id := range []string{request, short(request)} {
		if status, err := workspaces.Status(ctx, id); err != nil || status.ID != request {
			t.Errorf("Status(%s) = %+v, %v", id, status, err)
		}
	}
	other, err := people.Submit(ctx, erasure.SubmitInput{RequestID: uuid.NewString(), RootID: root}, "a-service")
	if err != nil || other.RequestedBy != nil {
		t.Errorf("the submission of an actor with no UUID = %+v, %v", other, err)
	}

	for name, call := range map[string]func(string) error{
		"Status":    func(id string) error { _, err := people.Status(ctx, id); return err },
		"Inventory": func(id string) error { _, err := people.Inventory(ctx, id); return err },
		"Approve": func(id string) error {
			_, err := people.Approve(ctx, id, erasure.ApproveInput{InventoryDigest: "digest"}, actor)
			return err
		},
		"Abort": func(id string) error { _, err := people.Abort(ctx, id); return err },
		"Drain": func(id string) error { _, err := people.Drain(ctx, id); return err },
	} {
		for _, id := range []string{request, "no uuid"} {
			if err := erasure.ToAppError(call(id)); err == nil || err.ErrorCode != "not_found" {
				t.Errorf("%s of %q on another root = %v, want not_found", name, id, err)
			}
		}
	}
	mediator := "no uuid"
	for _, in := range []erasure.SubmitInput{
		{RequestID: "", RootID: root},
		{RequestID: request, RootID: "no uuid"},
		{RequestID: request, RootID: root, MediatingActor: &mediator},
	} {
		if _, err := workspaces.Submit(ctx, in, actor); err == nil || erasure.ToAppError(err).ErrorCode != "bad_request" {
			t.Errorf("Submit(%+v) = %v, want bad_request", in, err)
		}
	}
	if status, err := workspaces.Status(ctx, request); err != nil || status.Stage != erasure.StageSubmitted {
		t.Errorf("the request is %+v, %v, want it as it was submitted", status, err)
	}
}
