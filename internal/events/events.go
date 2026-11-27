// Package events is the progress stream of a run. The core emits events; sinks
// render them. Output is one line per event with no cursor control, so the same
// stream works on a terminal, in a CI job log, or in a watcher log.
package events

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

type Level int

const (
	Result  Level = iota // the final result line; shown even with -q
	Normal               // step transitions, decisions, agent tool calls
	Verbose              // agent prose, full commands
)

type Event struct {
	Time  time.Time      `json:"time"`
	Step  string         `json:"step"` // firehose | config | classify | review | ci | steward | gate | approver | push | approve | merge | result
	Msg   string         `json:"msg"`
	Level Level          `json:"-"`
	Data  map[string]any `json:"data,omitempty"`
}

type Sink interface {
	Emit(Event)
}

// Emitter is the handle the core uses.
type Emitter struct {
	sink Sink
	max  Level
	now  func() time.Time
}

func New(sink Sink, max Level) *Emitter {
	return &Emitter{sink: sink, max: max, now: time.Now}
}

func (e *Emitter) emit(l Level, step, msg string, data map[string]any) {
	if e == nil || e.sink == nil || l > e.max {
		return
	}
	e.sink.Emit(Event{Time: e.now(), Step: step, Msg: msg, Level: l, Data: data})
}

func (e *Emitter) Infof(step, format string, a ...any) {
	e.emit(Normal, step, fmt.Sprintf(format, a...), nil)
}

func (e *Emitter) Verbosef(step, format string, a ...any) {
	e.emit(Verbose, step, fmt.Sprintf(format, a...), nil)
}

func (e *Emitter) Data(step, msg string, data map[string]any) {
	e.emit(Normal, step, msg, data)
}

func (e *Emitter) Result(msg string, data map[string]any) {
	e.emit(Result, "result", msg, data)
}

// TextSink prints "15:04:05 step      message".
type TextSink struct {
	mu     sync.Mutex
	W      io.Writer
	Layout string // time layout; "15:04:05" when empty
}

func (s *TextSink) Emit(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	layout := s.Layout
	if layout == "" {
		layout = "15:04:05"
	}
	ts := ev.Time.Format(layout)
	indent := strings.Repeat(" ", len(ts)+11)
	msg := strings.ReplaceAll(strings.TrimRight(ev.Msg, "\n"), "\n", "\n"+indent)
	fmt.Fprintf(s.W, "%s %-9s %s\n", ts, ev.Step, msg)
}

// Leveled passes on only events up to Max.
type Leveled struct {
	Sink Sink
	Max  Level
}

func (l Leveled) Emit(ev Event) {
	if ev.Level <= l.Max {
		l.Sink.Emit(ev)
	}
}

// Multi sends every event to each sink.
type Multi []Sink

func (m Multi) Emit(ev Event) {
	for _, s := range m {
		s.Emit(ev)
	}
}

// JSONSink prints one JSON object per line.
type JSONSink struct {
	mu sync.Mutex
	W  io.Writer
}

func (s *JSONSink) Emit(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	s.W.Write(append(b, '\n'))
}

// Memory collects events, for tests.
type Memory struct {
	mu     sync.Mutex
	Events []Event
}

func (m *Memory) Emit(ev Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Events = append(m.Events, ev)
}

func (m *Memory) Lines() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.Events))
	for i, ev := range m.Events {
		out[i] = ev.Step + ": " + ev.Msg
	}
	return out
}
