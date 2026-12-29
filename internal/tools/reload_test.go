package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// busyAlpha is a claude chat in a pane, left busy by a typed /reload, its
// session file, saying status, in oldHome.
func busyAlpha(t *testing.T, status string) (reg *registry.Registry, term *fakeTerminal, id, oldHome string) {
	t.Helper()
	reg, chats := fleet(t)
	ctx := context.Background()
	term = &fakeTerminal{}
	withFakes(t, term)
	oldHome = t.TempDir()
	if err := os.MkdirAll(filepath.Join(oldHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(oldHome, "sessions", fmt.Sprintf("%d.json", os.Getpid()))
	if err := os.WriteFile(session, []byte(`{"sessionId":"s-alpha","status":"`+status+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, launched := "fake:1", launch.Spec{Bin: "/opt/claude"}.Encode()
	c, err := reg.Set(ctx, chats["alpha"].ChatID, registry.Patch{Home: &oldHome, Terminal: &ref, Launch: &launched})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "claude", SessionID: "s-alpha"}); err != nil {
		t.Fatal(err)
	}
	return reg, term, c.ChatID, oldHome
}

// ordered runs `reload` for alpha and returns the answer's chat.
func ordered(t *testing.T, reg *registry.Registry, args string) string {
	t.Helper()
	res, err := run(t, reg, nil, "reload", `{"chat":"alpha","typed":true,`+args+`}`)
	if err != nil {
		t.Fatal(err)
	}
	return res.Data.(launchData).ChatID
}

func work(t *testing.T, reg *registry.Registry, id string) error {
	t.Helper()
	bounded, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return WorkReload(bounded, reg, id)
}

// row is what a reader of the chat's running process takes from its record.
func row(t *testing.T, reg *registry.Registry, id string) []any {
	t.Helper()
	c, err := reg.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return []any{c.Home, c.Launch, c.Model}
}

// respawns is how many times the terminal was asked to replace a pane's process.
func respawns(term *fakeTerminal) int {
	n := 0
	for _, call := range term.took() {
		if strings.HasPrefix(call, "respawn ") {
			n++
		}
	}
	return n
}

// The move to another home restarts a chat recorded busy whose engine says
// idle, the row moving only then; a restart that fails leaves the row on the
// old home.
func TestReloadToAnotherHomeMovesTheRowAtTheRestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails error
	}{{name: "restarted"}, {name: "restart failed", fails: errors.New("no room")}} {
		t.Run(tc.name, func(t *testing.T) {
			reg, term, id, oldHome := busyAlpha(t, "idle")
			newHome := t.TempDir()
			before := row(t, reg, id)
			ordered(t, reg, `"model":"m2","home":"`+newHome+`"`)
			expect(t, "the record while the restart waits", row(t, reg, id), before)
			expect(t, "home on the record", before[0], oldHome)
			term.took()
			term.respawn = func() error { return tc.fails }
			if err := work(t, reg, id); !errors.Is(err, tc.fails) {
				t.Fatalf("the reload worker = %v; want %v", err, tc.fails)
			}
			expect(t, "panes respawned", respawns(term), 1)
			after := row(t, reg, id)
			if tc.fails != nil {
				expect(t, "the record after a failed restart", after, before)
				return
			}
			spec, err := launch.Decode(after[1].(string))
			expect(t, "the record after the restart", []any{after[0], spec.Env["CLAUDE_CONFIG_DIR"], after[2], err}, []any{newHome, newHome, "m2", nil})
		})
	}
}

// The newest of two reloads is the one restart, and the chat minted for the
// older one is dropped.
func TestASecondReloadReplacesTheWaitingOne(t *testing.T) {
	for _, tc := range []struct{ name, more string }{{"same chat", ""}, {"new chat", `"new":true,`}} {
		t.Run(tc.name, func(t *testing.T) {
			reg, term, id, _ := busyAlpha(t, "idle")
			ctx := context.Background()
			first, second := t.TempDir(), t.TempDir()
			older := ordered(t, reg, tc.more+`"home":"`+first+`"`)
			newer := ordered(t, reg, tc.more+`"home":"`+second+`"`)
			term.took()
			for range 2 { // each order started a worker
				if err := work(t, reg, id); err != nil {
					t.Fatal(err)
				}
			}
			expect(t, "panes respawned", respawns(term), 1)
			c, err := reg.Get(ctx, newer)
			expect(t, "home of the chat that runs", []any{c.Home, err}, []any{second, nil})
			if tc.more != "" {
				o, err := reg.Get(ctx, older)
				expect(t, "the chat minted for the older order", []any{o.State, o.EndReason, o.KilledAt != 0, err}, []any{"ended", "failed", true, nil})
			}
		})
	}
}

// A chat that stays busy is never restarted: past the limit its order is
// dropped and the record stays.
func TestReloadOfAChatBusyPastTheLimitRestartsNothing(t *testing.T) {
	reg, term, id, _ := busyAlpha(t, "busy")
	old := reloadLimit
	reloadLimit = 0
	t.Cleanup(func() { reloadLimit = old })
	before := row(t, reg, id)
	ordered(t, reg, `"home":"`+t.TempDir()+`"`)
	term.took()
	err := work(t, reg, id)
	expect(t, "the reload worker", errText(err), "reload chat "+id+": still busy after 0s, not restarted")
	expect(t, "panes respawned", respawns(term), 0)
	expect(t, "the record", row(t, reg, id), before)
	_, waits, err := reg.PendingReload(context.Background(), id)
	expect(t, "a restart still waiting", []any{waits, err}, []any{false, nil})
}

// running is what the chat's record says once its restart happened: home, the
// engine's home in the launch, model.
func running(t *testing.T, reg *registry.Registry, id string) []any {
	t.Helper()
	r := row(t, reg, id)
	spec, err := launch.Decode(r[1].(string))
	if err != nil {
		t.Fatal(err)
	}
	return []any{r[0], spec.Env["CLAUDE_CONFIG_DIR"], r[2]}
}

func waiting(t *testing.T, reg *registry.Registry, id string) (registry.ReloadOrder, bool) {
	t.Helper()
	o, ok, err := reg.PendingReload(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o, ok
}

// A later reload that names only a model keeps the home and the messages the
// waiting one asked for.
func TestASecondReloadKeepsWhatItDoesNotName(t *testing.T) {
	reg, term, id, _ := busyAlpha(t, "idle")
	home := t.TempDir()
	ordered(t, reg, `"home":"`+home+`","then":["carry on"]`)
	ordered(t, reg, `"model":"m3"`)
	o, _ := waiting(t, reg, id)
	expect(t, "the order", []any{o.Home, o.Model, o.Then}, []any{home, "m3", []string{"carry on"}})
	term.took()
	if err := work(t, reg, id); err != nil {
		t.Fatal(err)
	}
	expect(t, "panes respawned", respawns(term), 1)
	expect(t, "the record", running(t, reg, id), []any{home, home, "m3"})
}

// An order whose worker is gone restarts nothing and lends the next reload nothing.
func TestAnOrderWhoseWorkerIsGoneIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale registry.ReloadOrder
	}{
		{"never held", registry.ReloadOrder{At: 1}},
		{"waiting worker died", registry.ReloadOrder{At: time.Now().UnixMilli(), WorkerPID: os.Getpid(), WorkerStart: "gone"}},
		{"worker died restarting", registry.ReloadOrder{At: time.Now().UnixMilli(), WorkerPID: os.Getpid(), WorkerStart: "gone", Taken: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, term, id, oldHome := busyAlpha(t, "idle")
			tc.stale.Home = t.TempDir()
			if _, err := reg.SetReload(context.Background(), id, tc.stale); err != nil {
				t.Fatal(err)
			}
			ordered(t, reg, `"model":"m2"`)
			o, waits := waiting(t, reg, id)
			expect(t, "the new order", []any{o.Home, o.Model, o.Taken, waits}, []any{"", "m2", false, true})
			term.took()
			if err := work(t, reg, id); err != nil {
				t.Fatal(err)
			}
			expect(t, "panes respawned", respawns(term), 1)
			expect(t, "home on the record", row(t, reg, id)[0], oldHome)
		})
	}
}

// An order a worker took is restarted by that worker alone.
func TestAnOrderAWorkerTookIsLeftToIt(t *testing.T) {
	reg, term, id, _ := busyAlpha(t, "idle")
	ctx := context.Background()
	ordered(t, reg, `"home":"`+t.TempDir()+`"`)
	o, _ := waiting(t, reg, id)
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := reg.HoldReload(ctx, id, o.At+1, os.Getpid(), start, true)
	expect(t, "taking an order asked at another time", []any{other, err}, []any{false, nil})
	_, took, err := reg.HoldReload(ctx, id, o.At, os.Getpid(), start, true)
	expect(t, "taking the order", []any{took, err}, []any{true, nil})
	term.took()
	if err := work(t, reg, id); err != nil {
		t.Fatal(err)
	}
	expect(t, "panes respawned", respawns(term), 0)
	_, waits := waiting(t, reg, id)
	expect(t, "the taken order stays", waits, true)
}

// While another worker's restart is in flight, even a forced order waits.
func TestAForcedReloadWaitsOutARestartInFlight(t *testing.T) {
	reg, term, id, _ := busyAlpha(t, "idle")
	old := reloadLimit
	reloadLimit = 0
	t.Cleanup(func() { reloadLimit = old })
	ordered(t, reg, `"force":true,"home":"`+t.TempDir()+`"`)
	none := ""
	if _, err := reg.Set(context.Background(), id, registry.Patch{Terminal: &none, Host: &proc.Process{}}); err != nil {
		t.Fatal(err)
	}
	term.took()
	expect(t, "the reload worker", errText(work(t, reg, id)), "reload chat "+id+": still busy after 0s, not restarted")
	expect(t, "panes respawned", respawns(term), 0)
}

// A worker of an older binary brings no order: what it was started for is made one.
func TestAnOlderBinarysWorkerStillRestarts(t *testing.T) {
	reg, term, id, oldHome := busyAlpha(t, "idle")
	ctx := context.Background()
	before := running(t, reg, id)
	if err := AdoptReload(ctx, reg, id, registry.ReloadOrder{}); err != nil {
		t.Fatal(err)
	}
	term.took()
	if err := work(t, reg, id); err != nil {
		t.Fatal(err)
	}
	expect(t, "panes respawned", respawns(term), 1)
	expect(t, "the record", running(t, reg, id), before)

	home := t.TempDir()
	reg2, _, id2, _ := busyAlpha(t, "idle")
	ordered(t, reg2, `"home":"`+home+`"`)
	if err := AdoptReload(ctx, reg2, id2, registry.ReloadOrder{}); err != nil {
		t.Fatal(err)
	}
	o, _ := waiting(t, reg2, id2)
	expect(t, "a flagless worker keeps the waiting order", []any{o.Home, oldHome != home}, []any{home, true})
}

// A worker that cannot start fails no reload an earlier order's worker took.
func TestAReloadTakenBeforeItsWorkerFailedToStartStands(t *testing.T) {
	reg, _, id, _ := busyAlpha(t, "idle")
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	startWorker = func(ctx context.Context, _ string, _ ...string) error {
		o, _ := waiting(t, reg, id)
		if _, took, err := reg.HoldReload(ctx, id, o.At, os.Getpid(), start, true); err != nil || !took {
			t.Errorf("taking the order = %v, %v", took, err)
		}
		return errors.New("no process")
	}
	ordered(t, reg, `"home":"`+t.TempDir()+`"`)
	o, waits := waiting(t, reg, id)
	expect(t, "the order stays with the worker that took it", []any{o.Taken, waits}, []any{true, true})
}

// A chat restarted while the reload looked at it is not ordered from what was read before.
func TestReloadOfAChatRestartedMeanwhileIsRefused(t *testing.T) {
	reg, term, id, _ := busyAlpha(t, "idle")
	term.screen = emptyInput
	term.seen = func() {
		if _, err := reg.Set(context.Background(), id, registry.Patch{Host: &proc.Process{PID: 1}}); err != nil {
			t.Error(err)
		}
	}
	_, err := run(t, reg, nil, "reload", `{"chat":"alpha","home":"`+t.TempDir()+`"}`)
	expect(t, "reload", errText(err), "reload: chat "+id+" was restarted meanwhile, run reload again")
	_, waits := waiting(t, reg, id)
	expect(t, "a restart waiting", waits, false)
}

// A replaced order whose minted chat cannot be ended is said, the new reload standing.
func TestReloadStandsWhenTheReplacedChatCannotBeEnded(t *testing.T) {
	reg, _, id, _ := busyAlpha(t, "idle")
	if _, err := reg.SetReload(context.Background(), id, registry.ReloadOrder{New: "nobody", At: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	res, err := run(t, reg, nil, "reload", `{"chat":"alpha","typed":true,"model":"m2"}`)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "the answer names it", strings.Contains(res.Text, "; chat nobody, minted for the replaced reload, could not be ended:"), true)
}
