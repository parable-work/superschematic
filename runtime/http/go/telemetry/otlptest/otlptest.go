// Package otlptest is an OTLP/HTTP trace, metric and log receiver in the
// test's process (D67): an httptest server that takes the export requests a
// server, job or worker sends to OTEL_EXPORTER_OTLP_ENDPOINT, in protobuf,
// and keeps their spans, metrics and log records for the test to read. The
// runtime's own tests use it, and so do a stack's tests, which point the
// deployables they run at its URL.
package otlptest

import (
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// The kinds a Span has, as OTLP numbers them.
const (
	KindInternal = int(tracepb.Span_SPAN_KIND_INTERNAL)
	KindServer   = int(tracepb.Span_SPAN_KIND_SERVER)
	KindClient   = int(tracepb.Span_SPAN_KIND_CLIENT)
	KindProducer = int(tracepb.Span_SPAN_KIND_PRODUCER)
	KindConsumer = int(tracepb.Span_SPAN_KIND_CONSUMER)
)

// StatusError is the status code of a span that failed.
const StatusError = int(tracepb.Status_STATUS_CODE_ERROR)

// Span is a span the receiver took, with its IDs in lower-case hex, its
// attributes and its resource's as their values' text.
type Span struct {
	TraceID      string
	SpanID       string
	ParentSpanID string
	Name         string
	Kind         int
	Status       int
	Attributes   map[string]string
	Resource     map[string]string
}

// Service is the service.name of the span's resource.
func (s Span) Service() string {
	return s.Resource["service.name"]
}

func (s Span) String() string {
	return fmt.Sprintf("%s %q (kind %d, trace %s, span %s, parent %s)", s.Service(), s.Name, s.Kind, s.TraceID, s.SpanID, s.ParentSpanID)
}

// MetricPoint is a single data point of a received Metric.
type MetricPoint struct {
	Attributes map[string]string
	IntValue   int64
	FloatValue float64
	Count      uint64
	Sum        float64
}

// Metric is a metric the receiver took from /v1/metrics.
type Metric struct {
	Name     string
	Unit     string
	Kind     string // "sum", "gauge", "histogram"
	Points   []MetricPoint
	Resource map[string]string
}

// LogRecord is a log record the receiver took from /v1/logs, with its IDs in
// lower-case hex and its attributes and resource as their values' text.
type LogRecord struct {
	TraceID        string
	SpanID         string
	SeverityText   string
	SeverityNumber int
	Body           string
	Attributes     map[string]string
	Resource       map[string]string
}

// Receiver is the receiver; URL is what OTEL_EXPORTER_OTLP_ENDPOINT names.
type Receiver struct {
	URL string

	mu       sync.Mutex
	spans    []Span
	metrics  []Metric
	logs     []LogRecord
	requests int
	failures []string
}

// Start starts a receiver, which the test's cleanup closes.
func Start(t testing.TB) *Receiver {
	t.Helper()
	r := &Receiver{}
	server := httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(server.Close)
	r.URL = server.URL
	return r
}

// Spans are the spans taken so far, in the order they arrived.
func (r *Receiver) Spans() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.spans)
}

// Metrics are the metrics taken so far, in the order they arrived.
func (r *Receiver) Metrics() []Metric {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.metrics)
}

// Logs are the log records taken so far, in the order they arrived.
func (r *Receiver) Logs() []LogRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.logs)
}

// Requests is how many export requests arrived.
func (r *Receiver) Requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests
}

// Failures are the requests the receiver could not read, which a test
// expects none of.
func (r *Receiver) Failures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.failures)
}

// Wait waits up to timeout for a span that match reports, and returns it;
// it fails the test, listing the spans taken, when none arrives.
func (r *Receiver) Wait(t testing.TB, timeout time.Duration, what string, match func(Span) bool) Span {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, s := range r.Spans() {
			if match(s) {
				return s
			}
		}
		if time.Now().After(deadline) {
			var got []string
			for _, s := range r.Spans() {
				got = append(got, s.String())
			}
			t.Fatalf("no span %s arrived within %s; the receiver took %d requests, failed %v, and these spans:\n%s",
				what, timeout, r.Requests(), r.Failures(), strings.Join(got, "\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *Receiver) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		r.recordError(w, fmt.Errorf("%s %s is no OTLP export", req.Method, req.URL.Path))
		return
	}
	if ct := req.Header.Get("Content-Type"); ct != "application/x-protobuf" {
		r.recordError(w, fmt.Errorf("content type %q is not application/x-protobuf", ct))
		return
	}
	data, err := readBody(req)
	if err != nil {
		r.recordError(w, err)
		return
	}

	var resp proto.Message
	switch req.URL.Path {
	case "/v1/traces":
		spans, decErr := decodeTraces(data)
		if decErr != nil {
			r.recordError(w, decErr)
			return
		}
		r.mu.Lock()
		r.requests++
		r.spans = append(r.spans, spans...)
		r.mu.Unlock()
		resp = &coltracepb.ExportTraceServiceResponse{}
	case "/v1/metrics":
		ms, decErr := decodeMetrics(data)
		if decErr != nil {
			r.recordError(w, decErr)
			return
		}
		r.mu.Lock()
		r.requests++
		r.metrics = append(r.metrics, ms...)
		r.mu.Unlock()
		resp = &colmetricspb.ExportMetricsServiceResponse{}
	case "/v1/logs":
		ls, decErr := decodeLogs(data)
		if decErr != nil {
			r.recordError(w, decErr)
			return
		}
		r.mu.Lock()
		r.requests++
		r.logs = append(r.logs, ls...)
		r.mu.Unlock()
		resp = &collogspb.ExportLogsServiceResponse{}
	default:
		r.recordError(w, fmt.Errorf("%s %s is no OTLP export", req.Method, req.URL.Path))
		return
	}

	body, _ := proto.Marshal(resp)
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(body)
}

func (r *Receiver) recordError(w http.ResponseWriter, err error) {
	r.mu.Lock()
	r.requests++
	r.failures = append(r.failures, err.Error())
	r.mu.Unlock()
	http.Error(w, err.Error(), http.StatusBadRequest)
}

func readBody(req *http.Request) ([]byte, error) {
	var body io.Reader = req.Body
	if req.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	return io.ReadAll(body)
}

func decodeTraces(data []byte) ([]Span, error) {
	var export coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &export); err != nil {
		return nil, err
	}
	var spans []Span
	for _, rs := range export.GetResourceSpans() {
		resource := attributes(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				spans = append(spans, Span{
					TraceID:      hex.EncodeToString(s.GetTraceId()),
					SpanID:       hex.EncodeToString(s.GetSpanId()),
					ParentSpanID: hex.EncodeToString(s.GetParentSpanId()),
					Name:         s.GetName(),
					Kind:         int(s.GetKind()),
					Status:       int(s.GetStatus().GetCode()),
					Attributes:   attributes(s.GetAttributes()),
					Resource:     resource,
				})
			}
		}
	}
	return spans, nil
}

func decodeMetrics(data []byte) ([]Metric, error) {
	var export colmetricspb.ExportMetricsServiceRequest
	if err := proto.Unmarshal(data, &export); err != nil {
		return nil, err
	}
	var out []Metric
	for _, rm := range export.GetResourceMetrics() {
		resource := attributes(rm.GetResource().GetAttributes())
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				metric := Metric{
					Name:     m.GetName(),
					Unit:     m.GetUnit(),
					Resource: resource,
				}
				switch d := m.GetData().(type) {
				case *metricspb.Metric_Sum:
					metric.Kind = "sum"
					for _, dp := range d.Sum.GetDataPoints() {
						metric.Points = append(metric.Points, numberPoint(dp))
					}
				case *metricspb.Metric_Gauge:
					metric.Kind = "gauge"
					for _, dp := range d.Gauge.GetDataPoints() {
						metric.Points = append(metric.Points, numberPoint(dp))
					}
				case *metricspb.Metric_Histogram:
					metric.Kind = "histogram"
					for _, dp := range d.Histogram.GetDataPoints() {
						metric.Points = append(metric.Points, MetricPoint{
							Attributes: attributes(dp.GetAttributes()),
							Count:      dp.GetCount(),
							Sum:        dp.GetSum(),
						})
					}
				}
				out = append(out, metric)
			}
		}
	}
	return out, nil
}

func numberPoint(dp *metricspb.NumberDataPoint) MetricPoint {
	p := MetricPoint{Attributes: attributes(dp.GetAttributes())}
	switch v := dp.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsInt:
		p.IntValue = v.AsInt
		p.FloatValue = float64(v.AsInt)
	case *metricspb.NumberDataPoint_AsDouble:
		p.FloatValue = v.AsDouble
	}
	return p
}

func decodeLogs(data []byte) ([]LogRecord, error) {
	var export collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(data, &export); err != nil {
		return nil, err
	}
	var out []LogRecord
	for _, rl := range export.GetResourceLogs() {
		resource := attributes(rl.GetResource().GetAttributes())
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				out = append(out, LogRecord{
					TraceID:        hex.EncodeToString(lr.GetTraceId()),
					SpanID:         hex.EncodeToString(lr.GetSpanId()),
					SeverityText:   lr.GetSeverityText(),
					SeverityNumber: int(lr.GetSeverityNumber()),
					Body:           anyValueString(lr.GetBody()),
					Attributes:     attributes(lr.GetAttributes()),
					Resource:       resource,
				})
			}
		}
	}
	return out, nil
}

// attributes renders each attribute's value as text.
func attributes(kvs []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		out[kv.GetKey()] = anyValueString(kv.GetValue())
	}
	return out
}

func anyValueString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return v.GetStringValue()
	case *commonpb.AnyValue_IntValue:
		return fmt.Sprint(v.GetIntValue())
	case *commonpb.AnyValue_BoolValue:
		return fmt.Sprint(v.GetBoolValue())
	case *commonpb.AnyValue_DoubleValue:
		return fmt.Sprint(v.GetDoubleValue())
	default:
		return v.String()
	}
}
