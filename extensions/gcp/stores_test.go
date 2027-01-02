package gcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	ir "github.com/parable-work/superschematic/ir"
)

type checkingCloud struct {
	Cloud
	check func(context.Context, string) (bool, error)
}

func (c checkingCloud) SecretHasValue(ctx context.Context, _, id string) (bool, error) {
	return c.check(ctx, id)
}

func TestSecretListConcurrency(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := &ir.ResolvedEnvironment{Values: map[string]any{"project": "example", "region": "us-east1"}}
				for i := 2 * secretChecks; i > 0; i-- {
					env.Secrets = append(env.Secrets, &ir.StackSecret{ID: fmt.Sprintf("key-%02d", i)})
				}
				started := make(chan string, len(env.Secrets))
				release := make(chan struct{})
				problem := errors.New("version lookup failed")
				cloud := checkingCloud{check: func(ctx context.Context, id string) (bool, error) {
					started <- id
					if fail && id != "key-16" {
						<-ctx.Done()
						return false, ctx.Err()
					}
					<-release
					if fail {
						return false, problem
					}
					return id == "key-02" || id == "key-14", nil
				}}
				store := (Extension{Cloud: cloud}).SecretStore(secretProject, storedName, nil)
				var result []string
				var err error
				go func() { result, err = store.List(t.Context(), env) }()
				synctest.Wait()
				if got := len(started); got != secretChecks {
					t.Errorf("concurrent checks: %d, want %d", got, secretChecks)
				}
				close(release)
				synctest.Wait()
				if fail {
					if !errors.Is(err, problem) || result != nil || len(started) != secretChecks {
						t.Fatalf("failed checks: %v, %v, calls %d", result, err, len(started))
					}
					return
				}
				if err != nil || !slices.Equal(result, []string{"key-02", "key-14"}) || len(started) != len(env.Secrets) {
					t.Fatalf("checks: %v, %v, calls %d", result, err, len(started))
				}
			})
		})
	}
}
