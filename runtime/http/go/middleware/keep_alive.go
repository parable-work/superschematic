package middleware

import (
	"net/http"
	"strconv"
	"time"
)

// KeepAliveHeader is the response header that states how long the server
// keeps an idle connection: "Keep-Alive: timeout=60".
const KeepAliveHeader = "Keep-Alive"

// KeepAliveHint tells an HTTP/1 caller how long this server keeps an idle
// connection. It adds "Keep-Alive: timeout=N" to each response, with N in
// whole seconds. A generated SDK reads the header and drops its idle
// connection before the server closes it. Without the header, a caller that
// keeps a connection longer than the server does can write a request to a
// connection the server closes at the same moment, and the request fails.
//
// N is the idle timeout of the http.Server that serves the request, so the
// header follows the server's setting and needs none of its own. The
// middleware adds no header when the server has no idle timeout, when the
// handler runs outside an http.Server, and on HTTP/2, which forbids the
// header and ends an idle connection with GOAWAY.
func KeepAliveHint(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seconds := idleTimeoutSeconds(r); seconds > 0 {
			w.Header().Set(KeepAliveHeader, "timeout="+strconv.Itoa(seconds))
		}
		next.ServeHTTP(w, r)
	})
}

// idleTimeoutSeconds is how long the server of this request keeps an idle
// HTTP/1 connection, in whole seconds rounded down, or 0 when there is
// nothing to state. net/http uses ReadTimeout when IdleTimeout is zero, and
// has no idle timeout when the value it uses is zero or negative.
func idleTimeoutSeconds(r *http.Request) int {
	if r.ProtoMajor != 1 {
		return 0
	}
	server, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if !ok || server == nil {
		return 0
	}
	idle := server.IdleTimeout
	if idle == 0 {
		idle = server.ReadTimeout
	}
	if idle < time.Second {
		return 0
	}
	return int(idle / time.Second)
}
