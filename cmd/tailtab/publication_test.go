package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stocist/tailtab/internal/nm"
	"github.com/Stocist/tailtab/internal/node"
	"github.com/Stocist/tailtab/internal/proxy"
)

// Only status sampling is controlled. All guard preparation, event conversion,
// callbacks, and framing below use the real native-host implementation.
type publicationNode struct {
	*node.Node
	mu sync.Mutex
	st node.Status
}

func (n *publicationNode) Status() node.Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.st
}

func (n *publicationNode) commit(st node.Status) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.st = st
}

type delayedPreparation struct {
	backend
	calls             atomic.Int32
	captured, release chan struct{}
}

func (b *delayedPreparation) PrepareStatus() *nm.Event {
	ev := b.backend.PrepareStatus()
	if b.calls.Add(1) == 1 {
		close(b.captured)
		<-b.release // Delayed old command reply, after snapshot/guard preparation.
	}
	return ev
}

func awaitPublication(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for status publication")
	}
}

func publicationEvents(t *testing.T, data []byte) []nm.Event {
	t.Helper()
	var events []nm.Event
	for len(data) > 0 {
		if len(data) < 4 {
			t.Fatal("short native-message header")
		}
		n := int(binary.LittleEndian.Uint32(data[:4]))
		if n > len(data)-4 {
			t.Fatal("short native-message body")
		}
		var ev nm.Event
		if err := json.Unmarshal(data[4:4+n], &ev); err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
		data = data[4+n:]
	}
	return events
}

func publicationHarness(w io.Writer, st node.Status) (*host, *nodeBackend, *publicationNode) {
	h := &host{codec: nm.NewCodec(nil, w), proxyPort: 1111, proxyToken: "publication-test-token"}
	n := &publicationNode{Node: node.New(nil), st: st}
	b := &nodeBackend{h: h, node: n, proxy: &proxy.Server{}}
	h.be = b
	b.statusChanged(st) // Seed routing before enabling native status writes.
	h.initOK, h.initDone = true, true
	return h, b, n
}

func assertPublishedState(t *testing.T, ev nm.Event, st node.Status) {
	t.Helper()
	if ev.State != st.State || ev.Tailnet != st.Tailnet || ev.ExitNode != st.ExitNode ||
		ev.ExitNodeActive != st.ExitNodeActive || !slices.Equal(ev.SubnetRoutes, st.SubnetRoutes) {
		t.Fatalf("published state = %+v, want routing from %+v", ev, st)
	}
}

func assertGuardState(t *testing.T, p *proxy.Server, st node.Status) {
	t.Helper()
	if p.ExitActive() != st.ExitNodeActive || p.MagicDNSSuffix() != st.Tailnet ||
		!slices.Equal(p.SubnetRoutes(), parseRoutes(st.SubnetRoutes)) {
		t.Fatalf("guard = active:%v suffix:%s routes:%v, want %+v", p.ExitActive(), p.MagicDNSSuffix(), p.SubnetRoutes(), st)
	}
}

func TestDelayedCommandReplyCannotRegressPublishedRouting(t *testing.T) {
	base := node.Status{Revision: 1, State: "Running", Tailnet: "corp.example.com"}
	for _, tc := range []struct {
		name       string
		old, fresh node.Status
	}{
		{"subnet-added", base, node.Status{Revision: 2, State: "Running", Tailnet: base.Tailnet, SubnetRoutes: []string{"10.42.0.0/16"}}},
		{"exit-selected", base, node.Status{Revision: 2, State: "Running", Tailnet: base.Tailnet, ExitNode: "exit", ExitNodeActive: true}},
		{"exit-offline", node.Status{Revision: 1, State: "Running", Tailnet: base.Tailnet, ExitNode: "exit", ExitNodeActive: true}, node.Status{Revision: 2, State: "Running", Tailnet: base.Tailnet, ExitNode: "exit"}},
		{"account-switch", base, node.Status{Revision: 2, State: "Running", Tailnet: "other.example.com", SubnetRoutes: []string{"192.168.50.0/24"}, ExitNode: "other-exit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h, b, n := publicationHarness(&out, tc.old)
			captured, release := make(chan struct{}), make(chan struct{})
			h.be = &delayedPreparation{backend: b, captured: captured, release: release}
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			oldDone, newDone := make(chan struct{}), make(chan struct{})
			go func() { defer close(oldDone); h.sendStatus() }()
			awaitPublication(t, captured)
			n.commit(tc.fresh)
			go func() { defer close(newDone); b.statusChanged(tc.fresh) }()
			// The entire old publication, not just JSON Write, owns the lock.
			if h.publishMu.TryLock() {
				h.publishMu.Unlock()
				t.Error("old prepared snapshot is not protected until its frame write")
			}
			assertGuardState(t, b.proxy, tc.old)
			unblock()
			awaitPublication(t, oldDone)
			awaitPublication(t, newDone)
			events := publicationEvents(t, out.Bytes())
			if len(events) != 2 {
				t.Fatalf("got %d events, want old reply then new callback", len(events))
			}
			assertPublishedState(t, events[0], tc.old)
			assertPublishedState(t, events[1], tc.fresh)
			assertGuardState(t, b.proxy, tc.fresh)
		})
	}
}

// Observe the guard at the actual JSON write, not just after both callbacks.
type guardCheckingWriter struct {
	bytes.Buffer
	t *testing.T
	p *proxy.Server
}

func (w *guardCheckingWriter) Write(data []byte) (int, error) {
	if len(data) > 4 && data[0] == '{' {
		var ev nm.Event
		if err := json.Unmarshal(data, &ev); err != nil {
			w.t.Error(err)
		} else if ev.ExitNodeActive != w.p.ExitActive() || ev.Tailnet != w.p.MagicDNSSuffix() ||
			!slices.Equal(parseRoutes(ev.SubnetRoutes), w.p.SubnetRoutes()) {
			w.t.Errorf("frame written ahead of its guard: event=%+v active=%v suffix=%s routes=%v", ev, w.p.ExitActive(), w.p.MagicDNSSuffix(), w.p.SubnetRoutes())
		}
	}
	return w.Buffer.Write(data)
}

func TestCommandReplyAppliesLatestGuardBeforeCallbackDelivery(t *testing.T) {
	old := node.Status{Revision: 1, State: "Running", Tailnet: "old.example.com", ExitNode: "exit", ExitNodeActive: true, SubnetRoutes: []string{"10.41.0.0/16"}}
	fresh := node.Status{Revision: 2, State: "Running", Tailnet: "new.example.com", ExitNode: "exit", SubnetRoutes: []string{"10.42.0.0/16"}}
	w := &guardCheckingWriter{t: t}
	h, b, n := publicationHarness(w, old)
	w.p = b.proxy
	n.commit(fresh) // Its callback is deliberately not delivered yet.
	h.sendStatus()
	assertGuardState(t, b.proxy, fresh)
	b.statusChanged(old) // A still older callback cannot roll guard/frame back.
	b.statusChanged(fresh)
	for _, ev := range publicationEvents(t, w.Bytes()) {
		assertPublishedState(t, ev, fresh)
	}
}

func TestConcurrentRepliesAndCallbacksShareOnePublicationOrder(t *testing.T) {
	w := &guardCheckingWriter{t: t}
	initial := node.Status{State: "Running"}
	h, b, n := publicationHarness(w, initial)
	w.p = b.proxy
	const count = 64
	var wg sync.WaitGroup
	// Reply requests race with committed status transitions and delayed callbacks.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < count; j++ {
				h.sendStatus()
			}
		}()
	}
	for i := uint64(1); i <= count; i++ {
		st := node.Status{Revision: i, State: "Running", Tailnet: fmt.Sprintf("tail%d.example.com", i), SubnetRoutes: []string{fmt.Sprintf("10.%d.0.0/16", i)}, ExitNode: "exit", ExitNodeActive: i%2 != 0}
		n.commit(st)
		wg.Add(1)
		go func() { defer wg.Done(); b.statusChanged(st) }()
	}
	wg.Wait()
	var previous uint64
	for _, ev := range publicationEvents(t, w.Bytes()) {
		var revision uint64
		if ev.Tailnet != "" {
			if _, err := fmt.Sscanf(ev.Tailnet, "tail%d.example.com", &revision); err != nil {
				t.Fatal(err)
			}
		}
		if revision < previous {
			t.Fatalf("outbound status order regressed from %d to %d", previous, revision)
		}
		previous = revision
	}
	if previous != count {
		t.Fatalf("final frame revision = %d, want %d", previous, count)
	}
	assertGuardState(t, b.proxy, n.Status())
}

type pausedPublicationWriter struct {
	guardCheckingWriter
	once             sync.Once
	writing, release chan struct{}
}

func (w *pausedPublicationWriter) Write(data []byte) (int, error) {
	if len(data) > 4 {
		w.once.Do(func() { close(w.writing); <-w.release })
	}
	return w.guardCheckingWriter.Write(data)
}

func TestSlowFrameWriteKeepsMatchingGuardUntilPublicationCompletes(t *testing.T) {
	old := node.Status{Revision: 1, State: "Running", Tailnet: "old.example.com"}
	fresh := node.Status{Revision: 2, State: "Running", Tailnet: "new.example.com", ExitNode: "exit", SubnetRoutes: []string{"10.42.0.0/16"}}
	w := &pausedPublicationWriter{guardCheckingWriter: guardCheckingWriter{t: t}, writing: make(chan struct{}), release: make(chan struct{})}
	h, b, n := publicationHarness(w, old)
	w.p = b.proxy
	var once sync.Once
	unblock := func() { once.Do(func() { close(w.release) }) }
	defer unblock()
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(oldDone); h.sendStatus() }()
	awaitPublication(t, w.writing)
	n.commit(fresh)
	go func() { defer close(newDone); b.statusChanged(fresh) }()
	if h.publishMu.TryLock() {
		h.publishMu.Unlock()
		t.Error("publication lock was released before the complete frame write")
	}
	assertGuardState(t, b.proxy, old)
	unblock()
	awaitPublication(t, oldDone)
	awaitPublication(t, newDone)
	events := publicationEvents(t, w.Bytes())
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	assertPublishedState(t, events[0], old)
	assertPublishedState(t, events[1], fresh)
	assertGuardState(t, b.proxy, fresh)
}

type failedFirstPublication struct {
	bytes.Buffer
	failed bool
}

func (w *failedFirstPublication) Write(data []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("test write failure")
	}
	return w.Buffer.Write(data)
}

func TestFailedStatusWriteReleasesPublicationLock(t *testing.T) {
	w := &failedFirstPublication{}
	h, b, n := publicationHarness(w, node.Status{Revision: 1, State: "Running"})
	h.sendStatus()
	fresh := node.Status{Revision: 2, State: "Running", Tailnet: "corp.example.com", ExitNode: "exit"}
	n.commit(fresh)
	done := make(chan struct{})
	go func() { defer close(done); b.statusChanged(fresh) }()
	awaitPublication(t, done)
	events := publicationEvents(t, w.Bytes())
	if len(events) != 1 {
		t.Fatalf("got %d successfully written events, want 1", len(events))
	}
	assertPublishedState(t, events[0], fresh)
	assertGuardState(t, b.proxy, fresh)
}

func TestProxyInstallationAndInitialReplyUseLatestSnapshot(t *testing.T) {
	var out bytes.Buffer
	h := &host{codec: nm.NewCodec(nil, &out)}
	n := &publicationNode{Node: node.New(nil)}
	b := &nodeBackend{h: h, node: n}
	h.be = b
	old := node.Status{Revision: 1, State: "Running", Tailnet: "old.example.com", ExitNode: "exit", ExitNodeActive: true}
	n.commit(old)
	b.statusChanged(old) // No proxy and no emitted init reply yet.
	fresh := node.Status{Revision: 2, State: "Running", Tailnet: "new.example.com", ExitNode: "exit", SubnetRoutes: []string{"10.42.0.0/16"}}
	n.commit(fresh)
	p := &proxy.Server{}
	b.installProxy(p)
	b.statusChanged(old)
	if out.Len() != 0 {
		t.Fatal("a pre-init callback emitted a status frame")
	}
	h.initOK, h.initDone = true, true
	h.sendStatus()
	assertGuardState(t, p, fresh)
	assertPublishedState(t, publicationEvents(t, out.Bytes())[0], fresh)
	if !slices.Equal(p.SubnetRoutes(), []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}) {
		t.Fatal("initial guard lost the latest approved route")
	}
}
