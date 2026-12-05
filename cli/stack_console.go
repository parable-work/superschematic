package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// `superschematic stack dev --console-port <port>` serves the console's API
// over the environment it runs (#700): what the environment places, read
// from the environment the build resolved, and what its databases hold,
// read with the migration runner, as stack queue reads a queue. The API
// only reads, and it answers on loopback alone.

// localMigrationStatus is the local provisioner's read of a DB service's
// migration status (local.Provisioner.MigrationStatus).
type localMigrationStatus interface {
	MigrationStatus(ctx context.Context, req registry.ProvisionRequest, service string) ([]byte, error)
}

// consoleLive reads the databases stack dev runs with the provisioner.
type consoleLive struct {
	reader localMigrationStatus
	req    registry.ProvisionRequest
}

func (l consoleLive) MigrationStatus(ctx context.Context, service string) ([]byte, error) {
	return l.reader.MigrationStatus(ctx, l.req, service)
}

// consoleShutdownTimeout bounds the wait for the console's requests to
// finish once stack dev stops.
const consoleShutdownTimeout = 5 * time.Second

// serveConsole serves the console's API over env on 127.0.0.1:port until
// ctx is done or the returned stop is called: the DB services of hosted
// describe its databases, and prov reads what they hold now when it can.
func serveConsole(ctx context.Context, out io.Writer, port int, env *ir.ResolvedEnvironment, hosted map[string]console.Service, prov registry.Provisioner, req registry.ProvisionRequest) (func(), error) {
	described, err := console.Describe(env, hosted)
	if err != nil {
		return nil, err
	}
	var live console.Live
	if reader, ok := prov.(localMigrationStatus); ok {
		live = consoleLive{reader: reader, req: req}
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("--console-port %d: %w", port, err)
	}
	server := &http.Server{
		Handler:           console.Handler(described, live),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(out, "console: %v\n", err)
		}
	}()
	_, _ = fmt.Fprintf(out, "\nConsole API: http://%s/api/environment (read-only)\n", addr)
	return func() {
		sctx, cancel := context.WithTimeout(context.Background(), consoleShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(sctx)
		<-done
	}, nil
}
