package notify_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/notify/notifytest"
)

const wait = 5 * time.Second

func quiet(r *notify.Reporter) *notify.Reporter {
	r.SetLogf(func(string, ...any) {})
	return r
}

func TestSetShowsOnceAndLogs(t *testing.T) {
	r := notify.New()
	var mu sync.Mutex
	var logged []string
	r.SetLogf(func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, strings.TrimSpace(sprintf(format, args...)))
	})
	client := notifytest.New()
	detach := r.Attach(client, false)
	defer detach()

	r.Set("index.rebuild", notify.Warning, "Dexter: rebuilding (1 file)")
	// The same severity again only updates the text: no second message.
	r.Set("index.rebuild", notify.Warning, "Dexter: rebuilding (2 files)")
	r.Set("index.unavailable", notify.Error, "Dexter: the index is broken")

	client.WaitMessage(t, wait, protocol.MessageTypeError, "the index is broken")
	messages := client.Messages()
	if len(messages) != 2 {
		t.Fatalf("got %d messages, want 2:\n%s", len(messages), client.Dump())
	}
	if messages[0].Type != protocol.MessageTypeWarning || messages[0].Message != "Dexter: rebuilding (1 file)" {
		t.Fatalf("first message = %v", messages[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 2 || logged[0] != "Warning: rebuilding (1 file)" || logged[1] != "Error: the index is broken" {
		t.Fatalf("log = %q", logged)
	}
}

func TestClearSaysThatTheConditionStopped(t *testing.T) {
	r := quiet(notify.New())
	client := notifytest.New()
	defer r.Attach(client, false)()

	if r.Clear("watcher", "Dexter: watching again") {
		t.Fatal("Clear of a condition that is not active reported true")
	}
	r.Set("watcher", notify.Warning, "Dexter: cannot watch")
	if !r.Clear("watcher", "Dexter: watching again") {
		t.Fatal("Clear of an active condition reported false")
	}
	client.WaitMessage(t, wait, protocol.MessageTypeInfo, "watching again")
	if r.Active("watcher") || len(r.Conditions()) != 0 {
		t.Fatalf("condition is still active: %+v", r.Conditions())
	}
	if n := len(client.Messages()); n != 2 {
		t.Fatalf("got %d messages, want 2:\n%s", n, client.Dump())
	}
}

// An editor that attaches after a condition started still has to learn about
// it, and about work that is in progress.
func TestAttachReplaysConditionsAndWorkInProgress(t *testing.T) {
	r := quiet(notify.New())
	r.Set("root", notify.Warning, "Dexter: not a project")
	r.Set("index.rebuild", notify.Warning, "Dexter: rebuilding")
	r.Set("gone", notify.Warning, "Dexter: gone")
	r.Clear("gone", "")
	task := r.Begin("index.build", "Dexter: indexing", "12 files", false)

	late := notifytest.New()
	defer r.Attach(late, true)()
	late.WaitFor(t, wait, "replayed progress begin", func(e notifytest.Event) bool {
		return e.Method == protocol.MethodProgress && e.Kind == "begin" && e.Title == "Dexter: indexing" && e.Message == "12 files"
	})
	messages := late.Messages()
	if len(messages) != 2 || messages[0].Message != "Dexter: not a project" || messages[1].Message != "Dexter: rebuilding" {
		t.Fatalf("replayed messages in the wrong order or count:\n%s", late.Dump())
	}

	task.Report("40 files", -1)
	task.End("Dexter: indexed 40 files")
	late.WaitFor(t, wait, "progress end", func(e notifytest.Event) bool {
		return e.Method == protocol.MethodProgress && e.Kind == "end" && e.Message == "Dexter: indexed 40 files"
	})
	events := late.Events()
	var kinds []string
	for _, e := range events {
		if e.Method == protocol.MethodProgress {
			kinds = append(kinds, e.Kind)
		}
		if e.Method == protocol.MethodWorkDoneProgressCreate && e.Token == "" {
			t.Fatal("progress token is empty")
		}
	}
	if strings.Join(kinds, ",") != "begin,report,end" {
		t.Fatalf("progress kinds = %v:\n%s", kinds, late.Dump())
	}

	// Ended work is not replayed.
	later := notifytest.New()
	defer r.Attach(later, true)()
	later.WaitMessage(t, wait, protocol.MessageTypeWarning, "rebuilding")
	time.Sleep(20 * time.Millisecond)
	for _, e := range later.Events() {
		if e.Method != protocol.MethodWindowShowMessage {
			t.Fatalf("ended work was replayed:\n%s", later.Dump())
		}
	}
}

// A client without work-done progress gets a message at the start and at the
// end, but only when the work asks for that fallback.
func TestProgressFallsBackToMessages(t *testing.T) {
	r := quiet(notify.New())
	plain := notifytest.New()
	defer r.Attach(plain, false)()
	refusing := notifytest.New()
	refusing.RefuseProgress = true
	defer r.Attach(refusing, true)()

	task := r.Begin("index.reconcile", "Dexter: updating the index", "1000 changed files", true)
	task.Report("2000 changed files", -1)
	task.End("Dexter: updated 2400 files in 3s")
	silent := r.Begin("index.build", "Dexter: indexing", "", false)
	silent.End("Dexter: built")

	for _, client := range []*notifytest.Client{plain, refusing} {
		client.WaitMessage(t, wait, protocol.MessageTypeInfo, "updated 2400 files")
		messages := client.Messages()
		if len(messages) != 2 || messages[0].Message != "Dexter: updating the index: 1000 changed files" {
			t.Fatalf("fallback messages:\n%s", client.Dump())
		}
		for _, e := range client.Events() {
			if e.Method == protocol.MethodProgress {
				t.Fatalf("progress sent to a client that cannot show it:\n%s", client.Dump())
			}
		}
	}
}

func TestNilReporterIsSafe(t *testing.T) {
	var r *notify.Reporter
	r.Set("a", notify.Error, "x")
	r.Clear("a", "y")
	r.Notify(notify.Info, "z")
	task := r.Begin("b", "t", "m", true)
	task.Report("m", 1)
	task.End("e")
	r.Attach(notifytest.New(), true)()
	if r.Active("a") || r.Conditions() != nil {
		t.Fatal("nil reporter kept state")
	}
}

func TestDetachStopsDelivery(t *testing.T) {
	r := quiet(notify.New())
	client := notifytest.New()
	detach := r.Attach(client, false)
	r.Notify(notify.Warning, "Dexter: first")
	client.WaitMessage(t, wait, protocol.MessageTypeWarning, "first")
	detach()
	detach()
	r.Notify(notify.Warning, "Dexter: second")
	time.Sleep(20 * time.Millisecond)
	if n := len(client.Messages()); n != 1 {
		t.Fatalf("detached client received %d messages", n)
	}
}

func TestSummarize(t *testing.T) {
	cases := map[string][]string{
		"":                 nil,
		"/a.ex":            {"/a.ex"},
		"/a.ex and 2 more": {"/a.ex", "/b.ex", "/c.ex"},
	}
	for want, paths := range cases {
		if got := notify.Summarize(paths); got != want {
			t.Errorf("Summarize(%v) = %q, want %q", paths, got, want)
		}
	}
}

func sprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// slowClient takes a while to accept each message, as an editor on a busy
// connection does.
type slowClient struct {
	*notifytest.Client
}

func (c slowClient) ShowMessage(ctx context.Context, params *protocol.ShowMessageParams) error {
	time.Sleep(100 * time.Millisecond)
	return c.Client.ShowMessage(ctx, params)
}

// Flush returns only after every attached editor got the reports so far, so
// a daemon that is about to close its connections does not lose its last one.
func TestFlushWaitsForDelivery(t *testing.T) {
	r := notify.New()
	r.SetLogf(func(string, ...any) {})
	client := slowClient{notifytest.New()}
	detach := r.Attach(client, false)
	defer detach()
	r.Set("root.gone", notify.Error, "Dexter: the project directory was moved")
	r.Flush(5 * time.Second)
	if len(client.Messages()) != 1 {
		t.Fatalf("Flush returned before delivery:\n%s", client.Dump())
	}
}

func TestCount(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want string
	}{{0, "0 files"}, {1, "1 file"}, {2, "2 files"}} {
		if got := notify.Count(tc.n, "file", "files"); got != tc.want {
			t.Errorf("Count(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
	if got := notify.Duration(time.Minute); got != "1 minute" {
		t.Errorf("Duration(1m) = %q", got)
	}
	if got := notify.Duration(30 * time.Second); got != "30 seconds" {
		t.Errorf("Duration(30s) = %q", got)
	}
}

// A panic in one request ends with the request. The editors that are attached
// see it once; an editor that attaches later, perhaps hours later, must not
// get a red popup for it. A panic in background work stays and is replayed,
// because that work can be incomplete after it.
func TestRequestPanicIsNotReplayedToLaterEditors(t *testing.T) {
	r := quiet(notify.New())
	now := notifytest.New()
	defer r.Attach(now, false)()
	r.Panicked(notify.RequestKind, "hover", "boom", nil)
	got := now.WaitMessage(t, wait, protocol.MessageTypeError, "Dexter: internal error in hover (boom). Dexter continues.")
	if !strings.Contains(got.Message, "`dexter log`") || strings.Contains(got.Message, "incomplete") {
		t.Errorf("request panic message = %q", got.Message)
	}
	r.Panicked("index", "the background index pass", "bad", nil)
	now.WaitMessage(t, wait, protocol.MessageTypeError, "the background index pass (bad)")

	later := notifytest.New()
	defer r.Attach(later, false)()
	later.WaitMessage(t, wait, protocol.MessageTypeError, "the background index pass (bad)")
	time.Sleep(20 * time.Millisecond)
	for _, m := range later.Messages() {
		if strings.Contains(m.Message, "hover") {
			t.Errorf("a later editor got the request panic: %q", m.Message)
		}
	}
	if !r.Active(notify.InternalPrefix + notify.RequestKind) {
		t.Error("the request panic is not in the status")
	}
}

// A later request panic reaches an editor that attached after the first one,
// once; an editor that already saw a request panic gets no second popup.
func TestLaterRequestPanicReachesNewEditors(t *testing.T) {
	r := quiet(notify.New())
	first := notifytest.New()
	defer r.Attach(first, false)()
	r.Panicked(notify.RequestKind, "hover", "boom", nil)
	first.WaitMessage(t, wait, protocol.MessageTypeError, "internal error in hover (boom)")

	later := notifytest.New()
	defer r.Attach(later, false)()
	r.Panicked(notify.RequestKind, "completion", "bang", nil)
	later.WaitMessage(t, wait, protocol.MessageTypeError, "internal error in completion (bang)")
	r.Panicked(notify.RequestKind, "hover", "again", nil)
	r.Flush(wait)
	time.Sleep(20 * time.Millisecond)
	for name, c := range map[string]*notifytest.Client{"first": first, "later": later} {
		n := 0
		for _, m := range c.Messages() {
			if strings.Contains(m.Message, "internal error in") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s editor got %d request panic popups, want 1", name, n)
		}
	}
}

// The start and the end of work that a Task shows go as messages only to
// editors without work-done progress; the others see the progress.
// An editor that declares progress but refuses to create it still learns
// that the first build started and ended: after the refusal it gets the
// messages that editors without progress get.
func TestEditorThatRefusesProgressGetsTheMessages(t *testing.T) {
	r := quiet(notify.New())
	refusing := notifytest.New()
	refusing.RefuseProgress = true
	defer r.Attach(refusing, true)()

	task := r.Begin("index.build", "Dexter: building the index", "", false)
	r.SetWith("index.build", notify.Info, "Dexter: building", notify.SetOptions{ProgressFallback: true})
	task.End("Dexter: built")
	r.Clear("index.build", "Dexter: built")

	refusing.WaitMessage(t, wait, protocol.MessageTypeInfo, "Dexter: built")
	if n := len(refusing.Messages()); n != 2 {
		t.Errorf("an editor that refused progress got %d messages, want the start and the end:\n%s", n, refusing.Dump())
	}
}

func TestProgressFallbackConditionSkipsProgressEditors(t *testing.T) {
	r := quiet(notify.New())
	progress := notifytest.New()
	defer r.Attach(progress, true)()
	plain := notifytest.New()
	defer r.Attach(plain, false)()

	r.SetWith("index.build", notify.Info, "Dexter: building", notify.SetOptions{ProgressFallback: true})
	task := r.Begin("index.build", "Dexter: building the index", "", false)
	task.End("Dexter: built")
	r.Clear("index.build", "Dexter: built")

	plain.WaitMessage(t, wait, protocol.MessageTypeInfo, "Dexter: built")
	progress.WaitFor(t, wait, "progress end", func(e notifytest.Event) bool {
		return e.Method == protocol.MethodProgress && e.Kind == "end"
	})
	if n := len(plain.Messages()); n != 2 {
		t.Errorf("an editor without progress got %d messages, want 2:\n%s", n, plain.Dump())
	}
	if n := len(progress.Messages()); n != 0 {
		t.Errorf("an editor with progress got %d messages, want 0:\n%s", n, progress.Dump())
	}

	r.SetWith("index.build", notify.Info, "Dexter: building again", notify.SetOptions{ProgressFallback: true})
	late := notifytest.New()
	defer r.Attach(late, true)()
	time.Sleep(20 * time.Millisecond)
	if n := len(late.Messages()); n != 0 {
		t.Errorf("a progress editor that attached later got %d messages:\n%s", n, late.Dump())
	}
}
