package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"regexp"
	"sync"

	"github.com/Stocist/tailtab/internal/nm"
	"github.com/Stocist/tailtab/internal/node"
	"github.com/Stocist/tailtab/internal/proxy"
	"tailscale.com/tsnet"
)

// nodeRuntime permits deterministic status-delivery tests without a control server.
type nodeRuntime interface {
	Start(profileID, browser, controlURL string) error
	TSNet() *tsnet.Server
	Status() node.Status
	RefreshStatus()
	SetWantRunning(bool) error
	SetExitNode(string) error
	Logout() error
	SwitchAccount(string) error
	AddAccount(string) error
	Close() error
}

type nodeBackend struct {
	h     *host
	node  nodeRuntime
	proxy *proxy.Server

	// Protected by h.publishMu, along with guard application and frame writes.
	appliedStatus node.Status
}

func (b *nodeBackend) Init(profileID, browser, controlURL string) error {
	if err := b.node.Start(profileID, browser, controlURL); err != nil {
		return err
	}
	// Bind before login so the browser can use one stable port.
	p, err := proxy.Start(b.node.TSNet(), b.h.token())
	if err != nil {
		return err
	}
	b.installProxy(p)
	log.Printf("proxy listening on 127.0.0.1:%d", p.Port())
	return nil
}

// installProxy seeds the listener under the same publication lock as callbacks
// and command replies. No status frame can describe an unseeded guard.
func (b *nodeBackend) installProxy(p *proxy.Server) {
	b.h.publishMu.Lock()
	defer b.h.publishMu.Unlock()
	b.h.mu.Lock()
	b.proxy = p
	b.h.proxyPort = p.Port()
	b.h.mu.Unlock()
	b.prepareStatusLocked(b.node.Status())
}

// prepareStatusLocked selects one monotonic snapshot, atomically applies its
// guard, and builds its event. The caller holds h.publishMu through the write.
func (b *nodeBackend) prepareStatusLocked(st node.Status) *nm.Event {
	if latest := b.node.Status(); latest.Revision >= st.Revision {
		st = latest
	}
	if st.Revision < b.appliedStatus.Revision {
		st = b.appliedStatus
	}
	b.proxy.SetRouting(st.Tailnet, st.ExitNodeActive, parseRoutes(st.SubnetRoutes), st.State == "Running")
	b.appliedStatus = st
	return statusEvent(st)
}

func (b *nodeBackend) statusChanged(st node.Status) {
	// Early callbacks still seed guard intent, but cannot emit pre-init frames.
	b.h.publishStatus(func() *nm.Event { return b.prepareStatusLocked(st) }, true)
}

// Browser names cross into a control-plane DNS label and must stay bounded.
var browserNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,15}$`)

// Invalid routes must not widen the proxy guard.
func parseRoutes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// PrepareStatus is called only by the host's ordered publication path. Command
// replies must apply the same snapshot they report, just like callbacks do.
func (b *nodeBackend) PrepareStatus() *nm.Event {
	return b.prepareStatusLocked(b.node.Status())
}

func statusEvent(st node.Status) *nm.Event {
	ev := nm.StatusEvent()
	ev.State = st.State
	ev.AuthURL = st.AuthURL
	ev.Tailnet = st.Tailnet
	ev.Hostname = st.Hostname
	ev.SelfIP = st.SelfIP
	ev.Error = st.Error
	ev.Warnings = st.Warnings
	ev.ExitNode = st.ExitNode
	ev.ExitNodeActive = st.ExitNodeActive
	for _, n := range st.ExitNodes {
		ev.ExitNodes = append(ev.ExitNodes, nm.ExitNode{
			ID:      n.ID,
			Name:    n.Name,
			DNSName: n.DNSName,
			Online:  n.Online,
			OS:      n.OS,
			Country: n.Country,
			City:    n.City,
		})
	}
	for _, a := range st.Accounts {
		ev.Accounts = append(ev.Accounts, nm.Account{ID: a.ID, Name: a.Name, DisplayName: a.DisplayName, Picture: a.Picture, Tailnet: a.Tailnet, Active: a.Active})
	}
	for _, p := range st.Peers {
		ev.Peers = append(ev.Peers, nm.Peer{Name: p.Name, DNSName: p.DNSName, IP: p.IP, Online: p.Online, OS: p.OS})
	}
	ev.SubnetRoutes = st.SubnetRoutes
	ev.ControlURL = st.ControlURL
	return ev
}

func (b *nodeBackend) RefreshStatus() { b.node.RefreshStatus() }

func (b *nodeBackend) SetWantRunning(up bool) error  { return b.node.SetWantRunning(up) }
func (b *nodeBackend) SetExitNode(id string) error   { return b.node.SetExitNode(id) }
func (b *nodeBackend) Logout() error                 { return b.node.Logout() }
func (b *nodeBackend) SwitchAccount(id string) error { return b.node.SwitchAccount(id) }
func (b *nodeBackend) AddAccount(controlURL string) error {
	return b.node.AddAccount(controlURL)
}
func (b *nodeBackend) Close() error {
	err := b.proxy.Close()
	if nerr := b.node.Close(); err == nil {
		err = nerr
	}
	return err
}

// backend isolates the message loop from tsnet for tests.
type backend interface {
	Init(profileID, browser, controlURL string) error
	// PrepareStatus runs under host.publishMu, before the matching frame write.
	PrepareStatus() *nm.Event
	RefreshStatus()
	SetWantRunning(up bool) error
	SetExitNode(id string) error
	Logout() error
	SwitchAccount(id string) error
	AddAccount(controlURL string) error
	Close() error
}

type host struct {
	codec *nm.Codec

	// Lock order: publishMu -> mu / node mutex / proxy mutex -> codec writer.
	// Never wait for publishMu while holding mu, or call a backend command
	// under publishMu (commands can synchronously deliver a status callback).
	publishMu sync.Mutex
	mu        sync.Mutex
	be        backend
	initTried bool
	initDone  bool
	initOK    bool
	fatal     error
	proxyPort int
	// proxyToken is sent only in status events and must never be logged.
	proxyToken string
}

func (h *host) token() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.proxyToken
}

func runHost() {
	// Generate the credential before listening so only this extension session
	// can borrow the profile's tailnet identity.
	token, err := proxy.NewToken()
	if err != nil {
		log.Printf("%v", err)
		os.Exit(1)
	}
	h := &host{codec: nm.NewCodec(os.Stdin, os.Stdout), proxyToken: token}
	be := &nodeBackend{h: h}
	be.node = node.New(be.statusChanged)
	h.be = be

	err = h.loop()
	h.close()
	if err != nil && !errors.Is(err, io.EOF) {
		log.Printf("message loop ended: %v", err)
		os.Exit(1)
	}
	log.Printf("browser closed the port; exiting")
}

// loop keeps processing command errors; framing and I/O errors are terminal.
func (h *host) loop() error {
	for {
		req, err := h.codec.Read()
		if err != nil {
			var bad *nm.BadJSONError
			if errors.As(err, &bad) {
				log.Printf("%v", bad)
				h.sendError(bad)
				continue
			}
			return err
		}
		if err := h.handle(req); err != nil {
			log.Printf("command %q: %v", req.Cmd, err)
			h.sendError(err)
		}
		h.mu.Lock()
		fatal := h.fatal
		h.mu.Unlock()
		if fatal != nil {
			return fatal
		}
	}
}

func (h *host) handle(req *nm.Request) error {
	switch req.Cmd {
	case nm.CmdInit:
		return h.handleInit(req)
	case nm.CmdStatus:
		h.mu.Lock()
		be, ready := h.be, h.initOK
		h.mu.Unlock()
		// LocalAPI reads can emit callbacks; never hold publishMu here.
		if ready && be != nil {
			be.RefreshStatus()
		}
		h.sendStatus()
		return nil
	case nm.CmdUp:
		return h.withBackend(func(be backend) error { return be.SetWantRunning(true) })
	case nm.CmdDown:
		return h.withBackend(func(be backend) error { return be.SetWantRunning(false) })
	case nm.CmdExitNode:
		id := req.ID
		return h.withBackend(func(be backend) error { return be.SetExitNode(id) })
	case nm.CmdLogout:
		return h.withBackend(backend.Logout)
	case nm.CmdSwitch:
		id := req.ID
		return h.withBackend(func(be backend) error { return be.SwitchAccount(id) })
	case nm.CmdAddAccount:
		if err := nm.ValidControlURL(req.ControlURL); err != nil {
			return err
		}
		controlURL := req.ControlURL
		return h.withBackend(func(be backend) error { return be.AddAccount(controlURL) })
	case "":
		return errors.New("message has no cmd field")
	default:
		return fmt.Errorf("unknown command %q", req.Cmd)
	}
}

// withBackend pushes the resulting status even when the backend call fails.
func (h *host) withBackend(f func(backend) error) error {
	h.mu.Lock()
	be, ok := h.be, h.initOK
	h.mu.Unlock()
	if !ok || be == nil {
		return errors.New("node is not started; send init first")
	}
	defer h.sendStatus()
	return f(be)
}

func (h *host) handleInit(req *nm.Request) error {
	h.mu.Lock()
	if h.initTried {
		h.mu.Unlock()
		// A second init could make two nodes share and corrupt one state directory.
		h.sendStatus()
		return errors.New("already initialised; a host process serves one profile")
	}
	// Validate browser input before deriving filesystem or DNS names.
	if !nm.ValidProfileID(req.ProfileID) {
		h.mu.Unlock()
		return fmt.Errorf("profileID %q is not a lowercase UUID", req.ProfileID)
	}
	if !browserNameRE.MatchString(req.Browser) {
		h.mu.Unlock()
		return fmt.Errorf("browser %q is not a short lowercase name", req.Browser)
	}
	if err := nm.ValidControlURL(req.ControlURL); err != nil {
		h.mu.Unlock()
		return err
	}
	be := h.be
	h.initTried = true
	h.mu.Unlock()

	if be == nil {
		return errors.New("no backend configured")
	}
	// Mark init done before its reply so later bus pushes cannot race ahead.
	defer func() {
		h.publishMu.Lock()
		defer h.publishMu.Unlock()
		h.mu.Lock()
		h.initDone = true
		h.mu.Unlock()
		h.publishStatusLocked(nil, false)
	}()
	if err := be.Init(req.ProfileID, req.Browser, req.ControlURL); err != nil {
		// A host without a node must fail rather than remain unusable.
		h.mu.Lock()
		h.fatal = err
		h.mu.Unlock()
		return err
	}
	h.mu.Lock()
	h.initOK = true
	h.mu.Unlock()
	return nil
}

// pushStatus drops bus pushes that race Init, keeping the init reply first.
func (h *host) pushStatus() {
	h.publishStatus(nil, true)
}

func (h *host) sendStatus() {
	h.publishStatus(nil, false)
}

// All status sources share this critical section: snapshot selection, guard
// application, event construction, and the complete framed write. The codec's
// own lock prevents byte interleaving, but cannot order prebuilt snapshots.
func (h *host) publishStatus(prepare func() *nm.Event, unsolicited bool) {
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	h.publishStatusLocked(prepare, unsolicited)
}

func (h *host) publishStatusLocked(prepare func() *nm.Event, unsolicited bool) {
	h.mu.Lock()
	be, ok, ready := h.be, h.initOK, h.initDone
	h.mu.Unlock()

	var ev *nm.Event
	if prepare != nil {
		ev = prepare() // Early callbacks still apply guard state during Init.
	}
	if unsolicited && !ready {
		return
	}
	if !ok {
		ev = nm.StatusEvent()
		ev.State = "NoState"
	} else if ev == nil && be != nil {
		ev = be.PrepareStatus()
	}
	if ev == nil {
		ev = nm.StatusEvent()
		ev.State = "NoState"
	}
	h.mu.Lock()
	ev.ProxyPort = h.proxyPort
	ev.ProxyToken = h.proxyToken
	h.mu.Unlock()
	if err := h.codec.Write(ev); err != nil {
		log.Printf("writing status event: %v", err)
	}
}

func (h *host) sendError(err error) {
	if werr := h.codec.Write(nm.ErrorEvent(err)); werr != nil {
		log.Printf("writing error event: %v", werr)
	}
}

func (h *host) close() {
	h.mu.Lock()
	be, ok := h.be, h.initTried
	h.mu.Unlock()
	if ok && be != nil {
		if err := be.Close(); err != nil {
			log.Printf("shutting down node: %v", err)
		}
	}
}
