package console

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"sync"
	"time"
)

// OutputLog keeps the last lines of each process stack dev runs, as stack
// dev prints them, each with the process's name in front ("[shop-api] "),
// for the console's output pages (#700): each process's output, and the
// lines of every process that carry one trace's ID, which is how a request
// is followed from a server through the calls it makes, the messages it
// enqueues and the workers that handle them. A line no name begins is
// stack dev's own, kept as the process StackProcess.
type OutputLog struct {
	mu sync.Mutex
	// keep is how many lines of each process the log keeps.
	keep  int
	seq   int64
	procs map[string]*processLines
	// now is the clock that stamps each line; tests set it.
	now func() time.Time
}

// StackProcess names stack dev's own lines: its progress, and each job
// run's start and end.
const StackProcess = "stack dev"

// DefaultKeptLines is how many lines of each process NewOutputLog keeps
// when told none.
const DefaultKeptLines = 2000

// processLines are the kept lines of one process, the oldest first.
type processLines struct {
	lines []OutputLine
	// total counts every line the process wrote, kept or not.
	total int64
}

// OutputLine is one line a process wrote.
type OutputLine struct {
	// Seq orders every line of every process: a later line has a greater
	// one.
	Seq     int64  `json:"seq"`
	At      string `json:"at"`
	Process string `json:"process"`
	Text    string `json:"text"`

	// TraceID and RequestID are the trace_id and request_id of a JSON log
	// line, the trace the line was written in and the request that wrote
	// it; empty for a line that carries none.
	TraceID   string `json:"traceId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

// NewOutputLog keeps the last keep lines of each process, DefaultKeptLines
// for 0.
func NewOutputLog(keep int) *OutputLog {
	if keep <= 0 {
		keep = DefaultKeptLines
	}
	return &OutputLog{keep: keep, procs: map[string]*processLines{}, now: time.Now}
}

// Tee returns a writer that writes to w and keeps each whole line written
// to it. A line that has not ended is kept once it ends.
func (l *OutputLog) Tee(w io.Writer) io.Writer {
	return &teeWriter{log: l, out: w}
}

// TeeProcess returns a writer that writes to w as Tee's does and keeps
// each whole line as a line of process, whatever it begins with: the
// output of a process that stack dev prints without its name in front,
// as it prints one binary's (BinaryProcess).
func (l *OutputLog) TeeProcess(w io.Writer, process string) io.Writer {
	return &teeWriter{log: l, out: w, process: process}
}

type teeWriter struct {
	log *OutputLog
	out io.Writer
	// process names the process of every line; empty reads it from the
	// line's prefix.
	process string

	mu      sync.Mutex
	pending []byte
}

func (t *teeWriter) Write(p []byte) (int, error) {
	n, err := t.out.Write(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = append(t.pending, p...)
	for {
		i := bytes.IndexByte(t.pending, '\n')
		if i < 0 {
			break
		}
		t.log.add(t.process, string(bytes.TrimRight(t.pending[:i], "\r")))
		t.pending = t.pending[i+1:]
	}
	return n, err
}

// prefix is the name stack dev writes in front of a process's line.
var prefix = regexp.MustCompile(`^\[([A-Za-z0-9][A-Za-z0-9._-]*)\] `)

// traceIDPattern is a W3C trace ID: 32 lowercase hex digits.
var traceIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// add keeps one line, of process, or when that is empty of the process
// its prefix names.
func (l *OutputLog) add(process, line string) {
	text := line
	if process == "" {
		process = StackProcess
		if m := prefix.FindStringSubmatch(line); m != nil {
			process, text = m[1], line[len(m[0]):]
		}
	}
	out := OutputLine{Process: process, Text: text}
	if len(text) > 0 && text[0] == '{' {
		var fields struct {
			TraceID   string `json:"trace_id"`
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal([]byte(text), &fields) == nil {
			if traceIDPattern.MatchString(fields.TraceID) {
				out.TraceID = fields.TraceID
			}
			out.RequestID = fields.RequestID
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	out.Seq = l.seq
	out.At = l.now().UTC().Format(time.RFC3339Nano)
	p := l.procs[process]
	if p == nil {
		p = &processLines{}
		l.procs[process] = p
	}
	p.total++
	p.lines = append(p.lines, out)
	if len(p.lines) > l.keep {
		p.lines = slices.Delete(p.lines, 0, len(p.lines)-l.keep)
	}
}

// ProcessOutput is what the log holds of one process's output.
type ProcessOutput struct {
	Process string `json:"process"`
	// Lines is how many lines the process wrote, of which the log keeps
	// the last ones.
	Lines int64 `json:"lines"`
	// Last is when it wrote its last line; empty before its first.
	Last string `json:"last,omitempty"`
}

// Processes are the processes the log holds lines of and each of names,
// by name.
func (l *OutputLog) Processes(names ...string) []ProcessOutput {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := map[string]bool{}
	var out []ProcessOutput
	add := func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		po := ProcessOutput{Process: name}
		if p := l.procs[name]; p != nil {
			po.Lines = p.total
			if len(p.lines) > 0 {
				po.Last = p.lines[len(p.lines)-1].At
			}
		}
		out = append(out, po)
	}
	for _, name := range names {
		add(name)
	}
	for name := range l.procs {
		add(name)
	}
	slices.SortFunc(out, func(a, b ProcessOutput) int { return cmp.Compare(a.Process, b.Process) })
	return out
}

// Lines are the kept lines of process after seq, the oldest first, up to
// limit: the last limit lines when after is 0.
func (l *OutputLog) Lines(process string, after int64, limit int) []OutputLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.procs[process]
	if p == nil {
		return []OutputLine{}
	}
	if after <= 0 {
		start := max(0, len(p.lines)-limit)
		return slices.Clone(p.lines[start:])
	}
	i, _ := slices.BinarySearchFunc(p.lines, after+1, func(line OutputLine, seq int64) int {
		switch {
		case line.Seq < seq:
			return -1
		case line.Seq > seq:
			return 1
		}
		return 0
	})
	end := min(len(p.lines), i+limit)
	return slices.Clone(p.lines[i:end])
}

// Trace are the kept lines of every process that carry the trace ID id, in
// the order they were written.
func (l *OutputLog) Trace(id string) []OutputLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []OutputLine{}
	for _, p := range l.procs {
		for _, line := range p.lines {
			if line.TraceID == id {
				out = append(out, line)
			}
		}
	}
	slices.SortFunc(out, func(a, b OutputLine) int { return cmp.Compare(a.Seq, b.Seq) })
	return out
}

// TraceSummary is one trace the log holds lines of.
type TraceSummary struct {
	TraceID string `json:"traceId"`
	// First is the trace's first kept line, and Last when its last one
	// was written.
	First     OutputLine `json:"first"`
	Last      string     `json:"last"`
	Lines     int        `json:"lines"`
	Processes []string   `json:"processes"`
}

// Traces are the traces the log holds lines of, the latest first, up to
// limit.
func (l *OutputLog) Traces(limit int) []TraceSummary {
	l.mu.Lock()
	defer l.mu.Unlock()
	byID := map[string]*TraceSummary{}
	var lastSeq = map[string]int64{}
	for _, p := range l.procs {
		for _, line := range p.lines {
			if line.TraceID == "" {
				continue
			}
			s := byID[line.TraceID]
			if s == nil {
				s = &TraceSummary{TraceID: line.TraceID, First: line}
				byID[line.TraceID] = s
			}
			if line.Seq < s.First.Seq {
				s.First = line
			}
			if line.Seq > lastSeq[line.TraceID] {
				lastSeq[line.TraceID], s.Last = line.Seq, line.At
			}
			s.Lines++
			if !slices.Contains(s.Processes, line.Process) {
				s.Processes = append(s.Processes, line.Process)
			}
		}
	}
	out := make([]TraceSummary, 0, len(byID))
	for _, s := range byID {
		slices.Sort(s.Processes)
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b TraceSummary) int { return cmp.Compare(lastSeq[b.TraceID], lastSeq[a.TraceID]) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
