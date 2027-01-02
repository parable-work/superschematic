package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
)

type registryCloud struct {
	Cloud
	logins []string
}

func (c *registryCloud) ContainerRegistryCredentials(_ context.Context, account string) (*RegistryCredentials, error) {
	c.logins = append(c.logins, account)
	return &RegistryCredentials{Username: account, Password: "test"}, nil
}

func TestPushHoldsLoginUntilDockerReturns(t *testing.T) {
	cloud := new(registryCloud)
	failed := errors.New("push failed")
	digest := "sha256:" + strings.Repeat("a", 64)
	builder := containerBuilder{ext: Extension{Exec: func(cmd *exec.Cmd) error {
		// Neither docker login nor docker push may race another login.
		select {
		case dockerPush <- struct{}{}:
			<-dockerPush
			t.Errorf("another build could log in during %s", cmd.Args[1])
		default:
		}
		if cmd.Args[1] == "push" {
			if cmd.Args[2] == "first" {
				return failed
			}
			_, _ = fmt.Fprintln(cmd.Stdout, digest)
		}
		return nil
	}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := builder.push(ctx, cloud, "canceled", "skip", io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled push returned %v", err)
	}
	if _, err := builder.push(t.Context(), cloud, "a", "first", io.Discard); !errors.Is(err, failed) {
		t.Fatalf("first push returned %v", err)
	}
	if got, err := builder.push(t.Context(), cloud, "b", "second", io.Discard); err != nil || got != digest {
		t.Fatalf("second push returned %q, %v", got, err)
	}
	if got := strings.Join(cloud.logins, ","); got != "a,b" {
		t.Fatalf("requested credentials for %s", got)
	}
}
