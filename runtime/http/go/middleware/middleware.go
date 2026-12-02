package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httprate"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// LoggerSetter stores a request-scoped logger in context.
type LoggerSetter func(context.Context, *zap.Logger) context.Context

// LoggerGetter loads a request-scoped logger from context.
type LoggerGetter func(context.Context) *zap.Logger

// IPAddressSetter stores a client IP address in context.
type IPAddressSetter func(context.Context, string) context.Context

// ContextValueSetter stores a caller-provided value in context.
type ContextValueSetter[T any] func(context.Context, T) context.Context

// ErrorResponder writes an error response with a caller-defined format.
type ErrorResponder func(http.ResponseWriter, *http.Request, int, string)

// Logger creates request-scoped loggers with common HTTP fields.
func Logger(baseLogger *zap.Logger, setLogger LoggerSetter) func(http.Handler) http.Handler {
	if baseLogger == nil {
		baseLogger = zap.NewNop()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			requestID := chimiddleware.GetReqID(ctx)

			w.Header().Set("X-Request-ID", requestID)

			requestLogger := baseLogger.With(
				zap.String("request_id", requestID),
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
			)

			if span := trace.SpanFromContext(ctx); span.SpanContext().IsValid() {
				sc := span.SpanContext()
				requestLogger = requestLogger.With(
					zap.String("trace_id", sc.TraceID().String()),
					zap.String("span_id", sc.SpanID().String()),
				)
			}

			if clientIP := requestctx.GetClientIP(r); clientIP != "" {
				requestLogger = requestLogger.With(zap.String("client_ip", clientIP))
			}

			next.ServeHTTP(w, r.WithContext(setLogger(ctx, requestLogger)))
		})
	}
}

// ContextValueWithClientIP injects a caller-provided value plus the resolved client IP.
func ContextValueWithClientIP[T any](
	value T,
	setValue ContextValueSetter[T],
	setIPAddress IPAddressSetter,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := setValue(r.Context(), value)
			ctx = setIPAddress(ctx, requestctx.GetClientIP(r))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func keyByClientIP(r *http.Request) (string, error) {
	if ip := chimiddleware.GetClientIP(r.Context()); ip != "" {
		return ip, nil
	}

	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}

	return ip, nil
}

// RateLimit returns a rate limiting middleware using httprate: at most
// requestLimit requests per client address in a sliding window of
// windowLength. Each replica counts in process unless an option names a
// store every replica shares (WithStore, D75). A route's check (D98)
// passes it uncounted, since the limit counts the runs alone.
func RateLimit(requestLimit int, windowLength time.Duration, getLogger LoggerGetter, opts ...RateLimitOption) func(http.Handler) http.Handler {
	return countsRuns(rateLimit(requestLimit, windowLength, getLogger, opts...))
}

// countsRuns is limit, which a route's check (requestctx.WithRouteCheck,
// D98) passes uncounted: a call of an MCP tool that is checked, confirmed
// and run takes one token, as a request does.
func countsRuns(limit func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		limited := limit(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requestctx.IsRouteCheck(r.Context()) {
				next.ServeHTTP(w, r)
				return
			}
			limited.ServeHTTP(w, r)
		})
	}
}

func rateLimit(requestLimit int, windowLength time.Duration, getLogger LoggerGetter, opts ...RateLimitOption) func(http.Handler) http.Handler {
	var cfg rateLimitConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	refuse := func(w http.ResponseWriter, r *http.Request) {
		logger := loggerFromContext(r.Context(), getLogger)
		logger.Warn("rate limit exceeded", zap.String("path", r.URL.Path))
		// The limiter has set Retry-After and the X-RateLimit headers.
		response.RequestError(w, r, http.StatusTooManyRequests, "Too Many Requests", "too_many_requests")
	}
	options := []httprate.Option{httprate.WithLimitHandler(refuse)}
	if cfg.counter != nil {
		options = append(options, httprate.WithLimitCounter(cfg.counter))
	}
	local := httprate.LimitBy(requestLimit, windowLength, keyByClientIP, options...)
	if cfg.store == nil {
		return local
	}
	shared := memorystore.NewRateLimiter(cfg.store, cfg.service, cfg.operation, requestLimit, windowLength)
	return func(next http.Handler) http.Handler {
		inProcess := local(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, _ := keyByClientIP(r)
			d, err := shared.Take(r.Context(), key, time.Now())
			if err != nil {
				if !errors.Is(err, memorystore.ErrUnavailable) {
					loggerFromContext(r.Context(), getLogger).Debug("the shared rate limit failed; the request is limited in process", zap.String("error", memorystore.RedactError(err)))
				}
				inProcess.ServeHTTP(w, r)
				return
			}
			// httprate's headers, as its limiter sets them.
			h := w.Header()
			h.Set("X-RateLimit-Limit", strconv.Itoa(d.Limit))
			h.Set("X-RateLimit-Reset", strconv.FormatInt(d.Reset.Unix(), 10))
			h.Set("X-RateLimit-Remaining", strconv.Itoa(d.Remaining))
			if !d.Allowed {
				h.Set("Retry-After", strconv.FormatInt(d.RetryAfterSeconds, 10))
				refuse(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimitOption configures RateLimit.
type RateLimitOption func(*rateLimitConfig)

type rateLimitConfig struct {
	counter            httprate.LimitCounter
	store              memorystore.Store
	service, operation string
}

// WithLimitCounter counts in counter in place of the process's own
// memory.
func WithLimitCounter(counter httprate.LimitCounter) RateLimitOption {
	return func(c *rateLimitConfig) { c.counter = counter }
}

// WithStore counts the route, service's operation, in store, which every
// replica of the API shares: the shared rate limit of an API whose config
// names a rateLimitStore (D75). The store-backed limiter holds no lock
// across its round trips, which httprate's holds around a LimitCounter.
// While the store is unavailable, or a call to it fails, the request is
// limited in process, each replica on its own budget. A nil or Disabled
// store counts in process alone, as without the option.
func WithStore(store memorystore.Store, service, operation string) RateLimitOption {
	return func(c *rateLimitConfig) {
		if store == nil || memorystore.IsDisabled(store) {
			return
		}
		c.store, c.service, c.operation = store, service, operation
	}
}

// BodyLimit limits the maximum request body size for a route.
func BodyLimit(megabytes int, respondError ErrorResponder) func(http.Handler) http.Handler {
	maxBytes := int64(megabytes) * 1024 * 1024

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > maxBytes {
				respondError(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("Request body too large (max %dMB)", megabytes))
				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// Timeout applies a request timeout and prevents partial writes on expiry.
func Timeout(timeout time.Duration, getLogger LoggerGetter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()

			done := make(chan struct{})
			panicChan := make(chan any, 1)

			tw := &timeoutWriter{
				header: make(http.Header),
			}

			go func() {
				defer func() {
					if p := recover(); p != nil {
						panicChan <- p
					}
				}()
				next.ServeHTTP(tw, r.WithContext(ctx))
				close(done)
			}()

			select {
			case p := <-panicChan:
				panic(p)
			case <-done:
				tw.mu.Lock()
				defer tw.mu.Unlock()

				dst := w.Header()
				for k, vv := range tw.header {
					dst[k] = vv
				}
				if !tw.wroteHeader {
					tw.code = http.StatusOK
				}
				w.WriteHeader(tw.code)
				_, _ = w.Write(tw.buf.Bytes())
			case <-ctx.Done():
				tw.mu.Lock()
				tw.timedOut = true
				tw.mu.Unlock()

				logger := loggerFromContext(r.Context(), getLogger)
				logger.Warn(
					"request timeout",
					zap.Duration("timeout", timeout),
					zap.String("path", r.URL.Path),
				)
				response.RequestError(w, r, http.StatusGatewayTimeout, "Gateway Timeout", "gateway_timeout")
			}
		})
	}
}

const maxErrorBodyCapture = 512

// HTTPServerError wraps HTTP 5xx status errors so spans emit a descriptive
// exception.type while preserving the underlying message and chain.
type HTTPServerError struct {
	err error
}

func NewHTTPServerError(status int) *HTTPServerError {
	return &HTTPServerError{
		err: fmt.Errorf("HTTP %d", status),
	}
}

func (e *HTTPServerError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *HTTPServerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// RequestLogMiddleware emits a single, information-dense log line per request.
// It captures identity (request id, trace), outcome (status, error body), and
// performance (duration, bytes) in one line. It names the request's span by
// its method and route template and sets http.route, and for 5xx responses it
// also records an OTel span error event so the tracing backend surfaces error
// details.
//
// Place this middleware after any middleware that enriches the request-scoped
// logger (for example an account or principal resolver) so the line carries
// those fields.
func RequestLogMiddleware(getLogger LoggerGetter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &responseRecorder{ResponseWriter: w}
			var panicked bool

			defer func() {
				if p := recover(); p != nil {
					panicked = true
					rec.status = http.StatusInternalServerError
					defer panic(p)
				}

				ctx := r.Context()
				logger := loggerFromContext(ctx, getLogger)

				status := rec.status
				if status == 0 {
					status = http.StatusOK
				}

				fields := []zap.Field{
					zap.Int("status", status),
					zap.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000.0),
					zap.Int("response_bytes", rec.bytesWritten),
				}

				if panicked {
					fields = append(fields, zap.Bool("panic", true))
				}

				route := chiRoutePattern(r)
				if route != "" {
					fields = append(fields, zap.String("http_route", route))
					if labeler, ok := otelhttp.LabelerFromContext(ctx); ok {
						labeler.Add(attribute.String("http.route", route))
					}
				}

				span := trace.SpanFromContext(ctx)
				if span.IsRecording() {
					if route != "" {
						// The server span is named by its method and route
						// template, which only the router knows (D67).
						span.SetAttributes(attribute.String("http.route", route))
						span.SetName(r.Method + " " + route)
					}
					if rec.errorCode != "" {
						span.SetAttributes(attribute.String("error.code", rec.errorCode))
					}
					if status >= 500 {
						attrs := []attribute.KeyValue{
							attribute.Int("http.response.status_code", status),
						}
						if route != "" {
							attrs = append(attrs, attribute.String("http.route", route))
						}
						if rec.errorCode != "" {
							attrs = append(attrs, attribute.String("error.code", rec.errorCode))
						}
						spanErr := NewHTTPServerError(status)
						span.RecordError(
							spanErr,
							trace.WithAttributes(attrs...),
						)
						span.SetStatus(codes.Error, spanErr.Error())
					}
				}

				if status >= 400 {
					body := rec.errorBody()
					if body != "" {
						fields = append(fields, zap.String("error_body", body))
					}
				}

				logger.Info("api-request", fields...)
			}()

			next.ServeHTTP(rec, r)
		})
	}
}

// ErrorCodeRecorder can be implemented by a response writer to capture an
// application error code (e.g., "WA-AU-001") for OpenTelemetry span attributes.
// The middleware's responseRecorder implements this interface so that error
// handlers can propagate the code without response headers or request context.
type ErrorCodeRecorder interface {
	SetErrorCode(code string)
}

// responseRecorder wraps http.ResponseWriter to capture status code, bytes
// written, and a truncated error body for 4xx/5xx responses.
type responseRecorder struct {
	http.ResponseWriter
	status       int
	bytesWritten int
	errorBuf     bytes.Buffer
	errorCode    string
}

// SetErrorCode stores the application error code for later use by the
// middleware when setting OTel span attributes.
func (cr *responseRecorder) SetErrorCode(code string) {
	cr.errorCode = code
}

func (cr *responseRecorder) WriteHeader(code int) {
	if cr.status != 0 {
		return
	}
	cr.status = code
	cr.ResponseWriter.WriteHeader(code)
}

func (cr *responseRecorder) Write(b []byte) (int, error) {
	if cr.status == 0 {
		cr.status = http.StatusOK
	}
	if cr.status >= 400 && cr.errorBuf.Len() < maxErrorBodyCapture {
		remaining := maxErrorBodyCapture - cr.errorBuf.Len()
		if len(b) > remaining {
			cr.errorBuf.Write(b[:remaining])
		} else {
			cr.errorBuf.Write(b)
		}
	}
	n, err := cr.ResponseWriter.Write(b)
	cr.bytesWritten += n
	return n, err
}

func (cr *responseRecorder) Unwrap() http.ResponseWriter {
	return cr.ResponseWriter
}

func (cr *responseRecorder) Flush() {
	if f, ok := cr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (cr *responseRecorder) errorBody() string {
	s := cr.errorBuf.String()
	if len(s) > maxErrorBodyCapture {
		return s[:maxErrorBodyCapture]
	}
	return s
}

func chiRoutePattern(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx != nil {
		return rctx.RoutePattern()
	}
	return ""
}

func loggerFromContext(ctx context.Context, getLogger LoggerGetter) *zap.Logger {
	if getLogger == nil {
		return zap.NewNop()
	}

	logger := getLogger(ctx)
	if logger == nil {
		return zap.NewNop()
	}

	return logger
}

type timeoutWriter struct {
	mu          sync.Mutex
	header      http.Header
	buf         bytes.Buffer
	code        int
	timedOut    bool
	wroteHeader bool
}

func (tw *timeoutWriter) Header() http.Header {
	return tw.header
}

func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut || tw.wroteHeader {
		return
	}

	tw.wroteHeader = true
	tw.code = code
}

func (tw *timeoutWriter) Write(b []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut {
		return 0, context.DeadlineExceeded
	}

	if !tw.wroteHeader {
		tw.wroteHeader = true
		tw.code = http.StatusOK
	}

	return tw.buf.Write(b)
}
