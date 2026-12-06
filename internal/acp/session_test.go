package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/rpc"
)

// fakeAgent is an in-process ACP agent: it answers session/new with incrementing
// ids and session/prompt with end_turn, recording the prompts it receives and
// optionally gating them to exercise turn serialization.
type fakeAgent struct {
	mu       sync.Mutex
	nextSess int
	prompts  []string        // session ids of prompts the agent handled
	lastNew  json.RawMessage // raw params of the most recent session/new

	started chan string   // if set, receives a session id when a prompt handler starts
	gate    chan struct{} // if set, prompt handlers block on it
	failNew bool          // if set, session/new fails
	fixedID string        // if set, session/new always returns this id

	// modes/models/configOptions returned in the session/new reply (nil = none).
	newModes         *acpModeState
	newModels        *acpModelState
	newConfigOptions []acpConfigOption
	// set_mode/set_model/set_config_option the agent received.
	lastSetMode         json.RawMessage
	lastSetModel        json.RawMessage
	lastSetConfigOption json.RawMessage
}

func (a *fakeAgent) handle(_ context.Context, req *rpc.Request) (any, error) {
	switch req.Method {
	case MethodNewSession:
		a.mu.Lock()
		if a.failNew {
			a.mu.Unlock()
			return nil, &rpc.Error{Code: rpc.CodeInternalError, Message: "session/new refused"}
		}
		a.lastNew = append(json.RawMessage(nil), req.Params...)
		a.nextSess++
		id := fmt.Sprintf("sess-%d", a.nextSess)
		if a.fixedID != "" {
			id = a.fixedID
		}
		res := NewSessionResult{SessionID: id, Modes: a.newModes, Models: a.newModels, ConfigOptions: a.newConfigOptions}
		a.mu.Unlock()
		return res, nil
	case MethodPrompt:
		var p PromptParams
		_ = json.Unmarshal(req.Params, &p)
		if a.started != nil {
			a.started <- p.SessionID
		}
		if a.gate != nil {
			<-a.gate
		}
		a.mu.Lock()
		a.prompts = append(a.prompts, p.SessionID)
		a.mu.Unlock()
		return PromptResult{StopReason: "end_turn"}, nil
	case MethodSetMode:
		a.mu.Lock()
		a.lastSetMode = append(json.RawMessage(nil), req.Params...)
		a.mu.Unlock()
		return nil, nil
	case MethodSetModel:
		a.mu.Lock()
		a.lastSetModel = append(json.RawMessage(nil), req.Params...)
		a.mu.Unlock()
		return nil, nil
	case MethodSetConfigOption:
		a.mu.Lock()
		a.lastSetConfigOption = append(json.RawMessage(nil), req.Params...)
		a.mu.Unlock()
		return nil, nil
	}
	return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: req.Method}
}

func (a *fakeAgent) gotPrompts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.prompts...)
}

// agentSpawner returns a SpawnFunc that wires each spawned process to agent.
func agentSpawner(t *testing.T, agent *fakeAgent) SpawnFunc {
	t.Helper()
	return func(_ context.Context, _ Key) (Process, error) {
		a, b := net.Pipe()
		agentConn := rpc.NewConn(a, rpc.HandlerFunc(agent.handle))
		t.Cleanup(func() { _ = agentConn.Close() })
		return newClient(b, nil), nil
	}
}

func newManager(t *testing.T, agent *fakeAgent, opts Options) *Manager {
	t.Helper()
	p := NewPool(agentSpawner(t, agent), nil, opts)
	t.Cleanup(func() { _ = p.Close() })
	return NewManager(p)
}

func openSession(t *testing.T, m *Manager, key Key) *Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := m.Open(ctx, key, NewSessionParams{Cwd: "/repo"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

// waitStarted waits for the agent to start a prompt handler and returns its
// session id. It fails the test fast (instead of hanging until the package
// timeout) if no prompt starts in time or a prompt in errs fails first.
func waitStarted(t *testing.T, agent *fakeAgent, errs <-chan error) string {
	t.Helper()
	select {
	case id := <-agent.started:
		return id
	case err := <-errs:
		t.Fatalf("prompt failed before its turn started: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a prompt turn to start")
	}
	return ""
}

func prompt(t *testing.T, m *Manager, id api.SessionID) PromptResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := m.Prompt(ctx, id, PromptParams{Prompt: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hi"}`)}})
	if err != nil {
		t.Fatalf("Prompt %s: %v", id, err)
	}
	return res
}

func TestOpenCreatesSession(t *testing.T) {
	m := newManager(t, &fakeAgent{}, Options{Max: 2})
	s := openSession(t, m, testKey)
	if s.ID != "sess-1" {
		t.Errorf("session ID = %q, want sess-1", s.ID)
	}
}

// TestNewSessionAlwaysSendsMCPServers pins the wire shape: mcpServers is a
// required ACP field, so even with none configured the request must carry it as
// an empty array (not null, not absent). A real agent (claude-agent-acp) rejects
// the missing key with Invalid params.
func TestNewSessionAlwaysSendsMCPServers(t *testing.T) {
	agent := &fakeAgent{}
	m := newManager(t, agent, Options{Max: 1})
	openSession(t, m, testKey) // openSession passes no MCPServers

	agent.mu.Lock()
	raw := agent.lastNew
	agent.mu.Unlock()

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("session/new params: %v", err)
	}
	v, ok := fields["mcpServers"]
	if !ok {
		t.Fatalf("session/new is missing the required mcpServers key: %s", raw)
	}
	if string(v) != "[]" {
		t.Errorf("mcpServers = %s, want [] (not null/absent)", v)
	}
}

func TestPromptRoutesToCorrectSession(t *testing.T) {
	agent := &fakeAgent{}
	m := newManager(t, agent, Options{Max: 2})

	s1 := openSession(t, m, testKey)
	s2 := openSession(t, m, testKey)

	if res := prompt(t, m, s1.ID); res.StopReason != "end_turn" {
		t.Errorf("StopReason = %q", res.StopReason)
	}
	prompt(t, m, s2.ID)
	prompt(t, m, s1.ID)

	// The agent received each prompt under the routed session's id, in order.
	want := []string{string(s1.ID), string(s2.ID), string(s1.ID)}
	if got := agent.gotPrompts(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("agent prompts = %v, want %v", got, want)
	}
}

func TestMultipleSessionsPerProcess(t *testing.T) {
	m := newManager(t, &fakeAgent{}, Options{Max: 1}) // one process for the key

	s1 := openSession(t, m, testKey)
	s2 := openSession(t, m, testKey)
	if s1.ID == s2.ID {
		t.Fatal("sessions share an id")
	}
	if s1.client != s2.client {
		t.Error("sessions were not hosted on the same (only) process")
	}
}

func TestPromptUnknownSession(t *testing.T) {
	m := newManager(t, &fakeAgent{}, Options{Max: 1})
	if _, err := m.Prompt(context.Background(), "nope", PromptParams{}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Prompt unknown = %v, want ErrNoSession", err)
	}
}

// TestOneActiveTurnPerProcess verifies that two sessions sharing a process do
// not run turns concurrently: the second prompt's handler must not start until
// the first turn is released.
func TestOneActiveTurnPerProcess(t *testing.T) {
	agent := &fakeAgent{started: make(chan string, 2), gate: make(chan struct{})}
	m := newManager(t, agent, Options{Max: 1})

	s1 := openSession(t, m, testKey)
	s2 := openSession(t, m, testKey)

	done1 := make(chan struct{})
	go func() {
		prompt(t, m, s1.ID)
		close(done1)
	}()

	// First turn's handler is running and gated.
	if got := waitStarted(t, agent, nil); got != string(s1.ID) {
		t.Fatalf("first started = %q, want %s", got, s1.ID)
	}

	done2 := make(chan struct{})
	go func() {
		prompt(t, m, s2.ID)
		close(done2)
	}()

	// While the first turn holds the process, the second handler must not start.
	select {
	case got := <-agent.started:
		t.Fatalf("second turn started (%q) while the first held the process", got)
	case <-time.After(150 * time.Millisecond):
	}

	close(agent.gate) // release both turns
	<-done1
	<-done2
	if got := waitStarted(t, agent, nil); got != string(s2.ID) {
		t.Errorf("second started = %q, want %s", got, s2.ID)
	}
}

func TestSessionHostingBlocksEviction(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	m := newManager(t, &fakeAgent{}, Options{Max: 1, IdleTTL: time.Minute, Now: clock.now})

	s := openSession(t, m, testKey)
	client := s.client

	clock.advance(2 * time.Minute)
	m.pool.evictIdle()
	select {
	case <-client.Done():
		t.Fatal("evicted a process that still hosts a session")
	case <-time.After(100 * time.Millisecond):
	}

	// Once the session closes, the now-idle process is evictable.
	m.Close(s.ID)
	clock.advance(2 * time.Minute)
	m.pool.evictIdle()
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("process not evicted after its last session closed")
	}
}

func TestOpenCapturesModesAndModels(t *testing.T) {
	agent := &fakeAgent{
		newModes: &acpModeState{
			CurrentModeID: "default",
			AvailableModes: []acpMode{
				{ID: "default", Name: "Default"},
				{ID: "think", Name: "Think harder", Description: "more reasoning"},
			},
		},
		newModels: &acpModelState{
			CurrentModelID: "sonnet",
			AvailableModels: []acpModel{
				{ModelID: "sonnet", Name: "Sonnet"},
				{ModelID: "opus", Name: "Opus", Description: "most capable"},
			},
		},
	}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	if s.CurrentModeID != "default" {
		t.Errorf("CurrentModeID = %q, want default", s.CurrentModeID)
	}
	if len(s.AvailableModes) != 2 || s.AvailableModes[1].ID != "think" || s.AvailableModes[1].Description != "more reasoning" {
		t.Errorf("AvailableModes = %+v", s.AvailableModes)
	}
	if s.CurrentModelID != "sonnet" {
		t.Errorf("CurrentModelID = %q, want sonnet", s.CurrentModelID)
	}
	// ACP's modelId maps onto the generic id.
	if len(s.AvailableModels) != 2 || s.AvailableModels[1].ID != "opus" || s.AvailableModels[1].Name != "Opus" {
		t.Errorf("AvailableModels = %+v", s.AvailableModels)
	}
}

func TestOpenWithoutModesOrModels(t *testing.T) {
	m := newManager(t, &fakeAgent{}, Options{Max: 1})
	s := openSession(t, m, testKey)
	if s.CurrentModeID != "" || s.AvailableModes != nil || s.CurrentModelID != "" || s.AvailableModels != nil {
		t.Errorf("expected empty mode/model state, got mode %q/%v model %q/%v",
			s.CurrentModeID, s.AvailableModes, s.CurrentModelID, s.AvailableModels)
	}
}

func TestSetModeAndSetModelRouteToSession(t *testing.T) {
	agent := &fakeAgent{}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.SetMode(ctx, s.ID, "think"); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := m.SetModel(ctx, s.ID, "opus"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	agent.mu.Lock()
	gotMode, gotModel := agent.lastSetMode, agent.lastSetModel
	agent.mu.Unlock()

	var mode SetModeParams
	if err := json.Unmarshal(gotMode, &mode); err != nil {
		t.Fatalf("set_mode params: %v", err)
	}
	if mode.SessionID != string(s.ID) || mode.ModeID != "think" {
		t.Errorf("set_mode = %+v, want sessionId=%s modeId=think", mode, s.ID)
	}
	var model SetModelParams
	if err := json.Unmarshal(gotModel, &model); err != nil {
		t.Fatalf("set_model params: %v", err)
	}
	if model.SessionID != string(s.ID) || model.ModelID != "opus" {
		t.Errorf("set_model = %+v, want sessionId=%s modelId=opus", model, s.ID)
	}
}

func TestOpenCapturesConfigOptions(t *testing.T) {
	// claude-agent-acp shape: permission modes on the legacy field, the model and
	// a thought level via configOptions.
	agent := &fakeAgent{
		newModes: &acpModeState{
			CurrentModeID:  "default",
			AvailableModes: []acpMode{{ID: "default", Name: "Default"}, {ID: "plan", Name: "Plan"}},
		},
		newConfigOptions: []acpConfigOption{
			{
				ID: "model", Category: "model", CurrentValue: "sonnet",
				Options: []acpConfigOptionChoice{
					{Value: "sonnet", Name: "Sonnet"}, {Value: "opus", Name: "Opus"},
				},
			},
			{
				ID: "reasoning", Category: "thought_level", CurrentValue: "medium",
				Options: []acpConfigOptionChoice{
					{Value: "low", Name: "Low"}, {Value: "medium", Name: "Medium"}, {Value: "high", Name: "High"},
				},
			},
		},
	}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	// Legacy modes captured as before.
	if s.CurrentModeID != "default" || len(s.AvailableModes) != 2 {
		t.Errorf("modes = %q/%+v", s.CurrentModeID, s.AvailableModes)
	}
	// Model from the config option (value -> id).
	if s.CurrentModelID != "sonnet" || len(s.AvailableModels) != 2 || s.AvailableModels[1].ID != "opus" {
		t.Errorf("models = %q/%+v", s.CurrentModelID, s.AvailableModels)
	}
	// Thought level as its own axis.
	if s.CurrentThoughtLevelID != "medium" || len(s.AvailableThoughtLevels) != 3 || s.AvailableThoughtLevels[2].ID != "high" {
		t.Errorf("thought levels = %q/%+v", s.CurrentThoughtLevelID, s.AvailableThoughtLevels)
	}
	if s.modelConfigID != "model" || s.thoughtConfigID != "reasoning" {
		t.Errorf("config ids = model:%q thought:%q", s.modelConfigID, s.thoughtConfigID)
	}
}

func TestOpenMapsEffortCategoryToThoughtLevel(t *testing.T) {
	// Older claude-agent-acp advertises its reasoning selector under the "effort"
	// category (id "effort") rather than the spec's "thought_level"; it must still
	// populate the thought-level axis and route sets to session/set_config_option.
	agent := &fakeAgent{
		newConfigOptions: []acpConfigOption{{
			ID: "effort", Category: "effort", CurrentValue: "medium",
			Options: []acpConfigOptionChoice{{Value: "low", Name: "Low"}, {Value: "high", Name: "High"}},
		}},
	}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	if s.CurrentThoughtLevelID != "medium" || len(s.AvailableThoughtLevels) != 2 || s.thoughtConfigID != "effort" {
		t.Fatalf("thought axis = %q/%+v id=%q, want the effort option captured", s.CurrentThoughtLevelID, s.AvailableThoughtLevels, s.thoughtConfigID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.SetThoughtLevel(ctx, s.ID, "high"); err != nil {
		t.Fatalf("SetThoughtLevel: %v", err)
	}
	agent.mu.Lock()
	gotConfig := agent.lastSetConfigOption
	agent.mu.Unlock()
	var cfg SetConfigOptionParams
	if err := json.Unmarshal(gotConfig, &cfg); err != nil {
		t.Fatalf("set_config_option params: %v", err)
	}
	if cfg.ConfigID != "effort" || cfg.Value != "high" {
		t.Errorf("set_config_option = %+v, want configId=effort value=high", cfg)
	}
}

func TestSetModelRoutesConfigOptionWhenConfigBacked(t *testing.T) {
	agent := &fakeAgent{
		newConfigOptions: []acpConfigOption{{
			ID: "model", Category: "model", CurrentValue: "sonnet",
			Options: []acpConfigOptionChoice{{Value: "sonnet"}, {Value: "opus"}},
		}},
	}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.SetModel(ctx, s.ID, "opus"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	agent.mu.Lock()
	gotModel, gotConfig := agent.lastSetModel, agent.lastSetConfigOption
	agent.mu.Unlock()
	// A config-backed model routes to set_config_option, not set_model.
	if gotModel != nil {
		t.Errorf("expected no session/set_model, got %s", gotModel)
	}
	var cfg SetConfigOptionParams
	if err := json.Unmarshal(gotConfig, &cfg); err != nil {
		t.Fatalf("set_config_option params: %v", err)
	}
	if cfg.ConfigID != "model" || cfg.Value != "opus" || cfg.SessionID != string(s.ID) {
		t.Errorf("set_config_option = %+v, want configId=model value=opus", cfg)
	}
}

func TestSetThoughtLevelRoutesToConfigOption(t *testing.T) {
	agent := &fakeAgent{
		newConfigOptions: []acpConfigOption{{
			ID: "reasoning", Category: "thought_level", CurrentValue: "medium",
			Options: []acpConfigOptionChoice{{Value: "low"}, {Value: "high"}},
		}},
	}
	m := newManager(t, agent, Options{Max: 1})
	s := openSession(t, m, testKey)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.SetThoughtLevel(ctx, s.ID, "high"); err != nil {
		t.Fatalf("SetThoughtLevel: %v", err)
	}
	agent.mu.Lock()
	gotConfig := agent.lastSetConfigOption
	agent.mu.Unlock()
	var cfg SetConfigOptionParams
	if err := json.Unmarshal(gotConfig, &cfg); err != nil {
		t.Fatalf("set_config_option params: %v", err)
	}
	if cfg.ConfigID != "reasoning" || cfg.Value != "high" {
		t.Errorf("set_config_option = %+v, want configId=reasoning value=high", cfg)
	}
}

func TestSetModeUnknownSession(t *testing.T) {
	m := newManager(t, &fakeAgent{}, Options{Max: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.SetMode(ctx, "nope", "x"); !errors.Is(err, ErrNoSession) {
		t.Errorf("SetMode unknown session err = %v, want ErrNoSession", err)
	}
}

// countingSpawner wraps agentSpawner, counting spawns.
type countingSpawner struct {
	spawn SpawnFunc
	mu    sync.Mutex
	n     int
}

func (c *countingSpawner) fn(ctx context.Context, key Key) (Process, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.spawn(ctx, key)
}

func (c *countingSpawner) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// newCountingManager is newManager with a spawn counter and an emitter.
func newCountingManager(t *testing.T, agent *fakeAgent, em Emitter, opts Options) (*Manager, *countingSpawner) {
	t.Helper()
	cs := &countingSpawner{spawn: agentSpawner(t, agent)}
	p := NewPool(cs.fn, em, opts)
	t.Cleanup(func() { _ = p.Close() })
	return NewManager(p), cs
}

// TestOpenReusesPrewarmedProcess pins that the first Open after provider.start
// pre-warmed a process lands on it rather than spawning a duplicate.
func TestOpenReusesPrewarmedProcess(t *testing.T) {
	m, cs := newCountingManager(t, &fakeAgent{}, nil, Options{Max: 4})
	if err := m.pool.Start(context.Background(), testKey); err != nil {
		t.Fatalf("Start: %v", err)
	}
	openSession(t, m, testKey)
	if cs.count() != 1 {
		t.Errorf("spawned %d, want 1 (pre-warmed process reused)", cs.count())
	}
	// A second session gets its own process so its turns can run in parallel.
	openSession(t, m, testKey)
	if cs.count() != 2 {
		t.Errorf("spawned %d after second Open, want 2", cs.count())
	}
}

// TestOpenFailureReleasesPlacement pins that a failed session/new undoes the
// placement's session credit: the process is left unoccupied, so the next Open
// reuses it instead of spawning.
func TestOpenFailureReleasesPlacement(t *testing.T) {
	agent := &fakeAgent{failNew: true}
	m, cs := newCountingManager(t, agent, nil, Options{Max: 4})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := m.Open(ctx, testKey, NewSessionParams{Cwd: "/repo"}); err == nil {
		t.Fatal("Open should surface the session/new failure")
	}
	agent.mu.Lock()
	agent.failNew = false
	agent.mu.Unlock()

	openSession(t, m, testKey)
	if cs.count() != 1 {
		t.Errorf("spawned %d, want 1 (failed placement left the process reusable)", cs.count())
	}
}

// TestSessionTurnScheduling proves where two sessions' turns run: each session
// opens, then both prompt while the agent gates every prompt handler. Turns are
// parallel when both handlers start before the gate opens (a deterministic
// barrier: a serialized second turn cannot start until the first returns).
func TestSessionTurnScheduling(t *testing.T) {
	tests := []struct {
		name         string
		max          int
		concurrent   bool
		wantSameProc bool
		wantParallel bool
	}{
		{name: "spread across processes", max: 2, wantSameProc: false, wantParallel: true},
		{name: "max one serializes", max: 1, wantSameProc: true, wantParallel: false},
		{name: "concurrent turns share a process", max: 4, concurrent: true, wantSameProc: true, wantParallel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{started: make(chan string, 2), gate: make(chan struct{})}
			m, _ := newCountingManager(t, agent, nil, Options{Max: tt.max, ConcurrentTurns: concurrentFor(tt.concurrent)})

			s1 := openSession(t, m, testKey)
			s2 := openSession(t, m, testKey)
			if same := s1.client == s2.client; same != tt.wantSameProc {
				t.Fatalf("sessions share a process = %v, want %v", same, tt.wantSameProc)
			}

			var wg sync.WaitGroup
			errs := make(chan error, 2)
			for _, s := range []*Session{s1, s2} {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_, err := m.Prompt(ctx, s.ID, PromptParams{Prompt: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hi"}`)}})
					if err != nil {
						errs <- fmt.Errorf("prompt %s: %w", s.ID, err)
					}
				})
			}
			// Open the gate on any exit so a failed assertion never strands the
			// gated handlers (and wg.Wait) until the package timeout.
			var gateOnce sync.Once
			openGate := func() { gateOnce.Do(func() { close(agent.gate) }) }
			t.Cleanup(func() { openGate(); wg.Wait() })

			waitStarted(t, agent, errs) // the first turn is running and gated
			select {
			case <-agent.started:
				if !tt.wantParallel {
					t.Error("second turn started while the first held the process")
				}
			case <-time.After(barrierWait(tt.wantParallel)):
				if tt.wantParallel {
					t.Error("second turn did not start while the first was in flight")
				}
			}
			openGate()
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
			if got := len(agent.gotPrompts()); got != 2 {
				t.Errorf("agent handled %d prompts, want 2", got)
			}
		})
	}
}

// barrierWait bounds how long TestSessionTurnScheduling waits for the second
// turn to start: generously when it must (a failure only on a real stall), and
// briefly when it must not (the serialized turn is blocked on the gate, so a
// short window suffices to catch an overlap).
func barrierWait(wantStart bool) time.Duration {
	if wantStart {
		return 2 * time.Second
	}
	return 100 * time.Millisecond
}

// TestConcurrentTurnsCrashFailsBothSessions covers a concurrent-turns provider
// dying mid-turn with two sessions' turns in flight on its one process: both
// prompts fail and both sessions get agent_error.
func TestConcurrentTurnsCrashFailsBothSessions(t *testing.T) {
	agent := &fakeAgent{started: make(chan string, 2), gate: make(chan struct{})}
	t.Cleanup(func() { close(agent.gate) }) // unblock the orphaned handlers
	em := &fakeEmitter{}
	m, _ := newCountingManager(t, agent, em, Options{Max: 4, ConcurrentTurns: concurrentFor(true)})

	s1 := openSession(t, m, testKey)
	s2 := openSession(t, m, testKey)
	if s1.client != s2.client {
		t.Fatal("concurrent-turns sessions should share one process")
	}

	errs := make(chan error, 2)
	for _, s := range []*Session{s1, s2} {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := m.Prompt(ctx, s.ID, PromptParams{Prompt: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hi"}`)}})
			errs <- err
		}()
	}
	waitStarted(t, agent, errs)
	waitStarted(t, agent, errs) // both turns in flight on the shared process

	_ = s1.client.Close() // the process dies mid-turn (not a pool retirement)

	for range 2 {
		if err := <-errs; err == nil {
			t.Error("Prompt succeeded on a crashed process")
		}
	}
	want := []api.StreamID{api.SessionStream(s1.ID), api.SessionStream(s2.ID)}
	waitFor(t, func() bool { return fmt.Sprint(em.agentErrorStreams()) == fmt.Sprint(want) }, "agent_error for both sessions")
}

// TestOpenRejectsDuplicateSessionID covers a provider handing a second process's
// session the id of a live session: Open fails, undoes the new placement's
// credit, and leaves the live session registered and promptable on its process.
func TestOpenRejectsDuplicateSessionID(t *testing.T) {
	agent := &fakeAgent{fixedID: "dup"}
	m := newManager(t, agent, Options{Max: 2})

	s1 := openSession(t, m, testKey)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s2, err := m.Open(ctx, testKey, NewSessionParams{Cwd: "/repo"})
	if !errors.Is(err, ErrDuplicateSession) {
		t.Fatalf("Open with colliding id: session=%v err=%v, want ErrDuplicateSession", s2, err)
	}

	m.mu.Lock()
	live := m.sessions[s1.ID]
	m.mu.Unlock()
	if live != s1 {
		t.Fatal("duplicate Open replaced the live session")
	}
	if res := prompt(t, m, s1.ID); res.StopReason != "end_turn" {
		t.Errorf("live session prompt stop = %q, want end_turn", res.StopReason)
	}

	// The second process got the rejected placement; its credit is undone, so
	// only the live session's process still hosts a session.
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	kp := m.pool.pools[testKey]
	if len(kp.procs) != 2 {
		t.Fatalf("pool holds %d processes, want 2", len(kp.procs))
	}
	for _, e := range kp.procs {
		want := 0
		if e.proc == Process(s1.client) {
			want = 1
		}
		if e.sessions != want {
			t.Errorf("process hosts %d sessions, want %d", e.sessions, want)
		}
	}
}
