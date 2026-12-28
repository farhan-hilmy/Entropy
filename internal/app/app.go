// Package app ties config, store, Toxiproxy and status checks together.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"entropy/internal/checks"
	"entropy/internal/config"
	"entropy/internal/containerhost"
	"entropy/internal/faults"
	"entropy/internal/store"
	"entropy/internal/toxiproxy"
)

const CheckInterval = 5 * time.Second

// RedetectInterval is how often, at most, an unreachable Toxiproxy at an
// auto-detected host makes Entropy look for the container host again.
const RedetectInterval = 15 * time.Second

// State is a status Entropy can prove. There is deliberately no "degraded".
type State string

const (
	NotChecked  State = "not_checked"
	Reachable   State = "reachable"
	Unreachable State = "unreachable"
	FaultActive State = "fault_active"
)

type Status struct {
	State State `json:"state"`
	// Detail says in plain words what is wrong (or what passed).
	Detail string `json:"detail,omitempty"`
	// Hint is what to do about it, when Entropy can tell.
	Hint string `json:"hint,omitempty"`
	// Raw is the technical error behind Detail, e.g. a socket error, when it
	// says more than Detail does.
	Raw       string    `json:"raw,omitempty"`
	CheckedAt time.Time `json:"checkedAt,omitzero"`
}

type SyncResult struct {
	At       time.Time      `json:"at"`
	Summary  *store.Summary `json:"summary,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
	Error    string         `json:"error,omitempty"`
}

type App struct {
	configPath string
	store      *store.Store
	log        *slog.Logger
	kick       chan struct{}
	editMu     sync.Mutex // one config edit at a time, so each one's hash check holds
	faults     *faults.Engine

	// builtin is the Toxiproxy inside Entropy, used when the config names no
	// toxiproxy.api; nil if it wasn't started (see UseBuiltin).
	builtin *toxiproxy.Builtin

	mu       sync.RWMutex
	tp       *toxiproxy.Client
	tpStatus Status
	// usingBuiltin: the last sync pointed tp at the built-in Toxiproxy.
	usingBuiltin bool
	// proxyErrs holds, by dependency, why its proxy couldn't be created in
	// the last check round, e.g. its port is taken.
	proxyErrs map[string]string
	deps     map[string]Status
	services map[string]Status
	lastSync SyncResult
	running  map[string]bool // "service/command" currently running
	// cmdHealth holds the last health-command result of services that have
	// one. It's kept apart from services, which every check round replaces.
	cmdHealth map[string]Status
	// autoPort is toxiproxy.api's port when its host is auto, else "".
	autoPort string
	// autoUpstreams are the ports of upstreams whose host is auto (built-in
	// Toxiproxy only), probed to find the container host.
	autoUpstreams []string
	host       *containerhost.Candidate // the detected container host; nil if none answered
	lastDetect time.Time
	// leftoversPending: clearing leftover faults at startup failed, so the
	// first check round that reaches Toxiproxy does it.
	leftoversPending bool
	// verifying: dependencies whose route is being checked; check rounds
	// leave them alone, so Entropy's own traffic doesn't count. routes holds
	// the last route check per "service/dependency".
	verifying map[string]bool
	routes    map[string]RouteCheck

	// depChecks is read-held by each dependency check while it runs, so a
	// route check can wait for the ones already in flight.
	depChecks sync.RWMutex

	run *activeRun // the experiment running now, if any
	// healthTook is how long each "service/command" took as a health check
	// last time; health runs aren't kept in the command history.
	healthTook map[string]time.Duration

	timings timingCache // each experiment's last timing check
}

func New(configPath string, st *store.Store, log *slog.Logger) *App {
	a := &App{
		configPath: configPath,
		store:      st,
		log:        log,
		kick:       make(chan struct{}, 1),
		tp:         toxiproxy.New(""), // set by Sync
		tpStatus:   Status{State: NotChecked},
		deps:       map[string]Status{},
		services:   map[string]Status{},
		running:    map[string]bool{},
		cmdHealth:  map[string]Status{},
	}
	a.faults = faults.New(a.client, log)
	a.faults.OnRemoved = func(string) { a.CheckSoon() }
	return a
}

// UseBuiltin gives the app the built-in Toxiproxy, which Sync uses whenever
// the config names no toxiproxy.api. Call it before the first Sync.
func (a *App) UseBuiltin(b *toxiproxy.Builtin) { a.builtin = b }

// Sync reloads the config file, reconciles it into the store and makes sure
// every dependency has a proxy in Toxiproxy. An invalid file changes nothing.
func (a *App) Sync(ctx context.Context) SyncResult {
	res := SyncResult{At: time.Now().UTC()}
	defer func() {
		a.mu.Lock()
		a.lastSync = res
		a.mu.Unlock()
		a.CheckSoon()
	}()

	cfg, err := config.Load(a.configPath)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if cfg.Builtin() && a.builtin == nil {
		res.Error = "toxiproxy.api is not set and the built-in Toxiproxy isn't running; set toxiproxy.api to use another Toxiproxy"
		return res
	}
	if w := a.resolveHost(ctx, cfg); w != "" {
		res.Warnings = append(res.Warnings, w)
	}
	sum, err := a.store.Sync(ctx, cfg, a.configPath)
	if err != nil {
		res.Error = "saving to the database: " + err.Error()
		return res
	}
	res.Summary = &sum
	res.Warnings = append(res.Warnings, a.timingWarnings(ctx, cfg.Experiments)...)

	api := cfg.Toxiproxy.API
	if cfg.Builtin() {
		api = a.builtin.URL()
	} else if a.builtin != nil {
		// Switched to an external Toxiproxy: free the ports the built-in one
		// held, which a container on localhost may need.
		a.builtin.Reset()
	}
	tp := toxiproxy.New(api)
	a.mu.Lock()
	a.tp = tp
	a.usingBuiltin = cfg.Builtin()
	a.mu.Unlock()
	res.Warnings = append(res.Warnings, ensureProxies(ctx, tp, cfg.Dependencies)...)

	// Every sync refreshes health commands, so a config change shows a current result.
	if svcs, err := a.store.Services(ctx); err == nil {
		a.startHealthCommands(context.WithoutCancel(ctx), svcs, func(store.Service) bool { return true })
	}
	return res
}

// resolveHost replaces the auto host in cfg with the container host, detected
// when toxiproxy.api is auto. When no host answers it falls back to localhost
// and returns a warning; the check loop keeps looking (see redetect).
func (a *App) resolveHost(ctx context.Context, cfg *config.Config) (warning string) {
	if cfg.Builtin() {
		return a.resolveBuiltinHosts(ctx, cfg)
	}
	port, auto := cfg.AutoAPIPort()
	if !auto {
		cfg.SetContainerHost(cfg.APIHost())
		a.mu.Lock()
		a.autoPort, a.autoUpstreams, a.host = "", nil, nil
		a.mu.Unlock()
		return ""
	}
	var found *containerhost.Candidate
	host := "localhost"
	if c, err := containerhost.Find(ctx, port, containerhost.Candidates(ctx)); err != nil {
		warning = err.Error() + ". Using localhost; Entropy keeps looking while Toxiproxy is unreachable."
	} else {
		found, host = &c, c.Host
		a.log.Info("container host detected", "host", c.Host, "via", c.Source)
	}
	cfg.SetContainerHost(host)
	a.mu.Lock()
	a.autoPort, a.autoUpstreams, a.host, a.lastDetect = port, nil, found, time.Now()
	a.mu.Unlock()
	return warning
}

// resolveBuiltinHosts does resolveHost for the built-in Toxiproxy. Its
// proxies run on this machine, so auto in an address is loopback. auto in an
// upstream is the container host: where a container's published port
// answers, e.g. the Podman VM's address on Windows.
func (a *App) resolveBuiltinHosts(ctx context.Context, cfg *config.Config) (warning string) {
	cfg.SetContainerHost(config.BuiltinHost)
	ports := cfg.AutoUpstreamPorts()
	var found *containerhost.Candidate
	if len(ports) > 0 {
		host := "localhost"
		if c, err := containerhost.FindPort(ctx, ports, containerhost.Candidates(ctx)); err != nil {
			warning = err.Error() + ". Using localhost for auto upstreams; Entropy keeps looking until the containers answer."
		} else {
			found, host = &c, c.Host
			a.log.Info("container host detected", "host", c.Host, "via", c.Source)
		}
		cfg.SetUpstreamHost(host)
	}
	a.mu.Lock()
	a.autoPort, a.autoUpstreams, a.host, a.lastDetect = "", ports, found, time.Now()
	a.mu.Unlock()
	return warning
}

// redetect syncs again when the container host, which auto stands for, wasn't
// found on the last sync and turns up, or when Toxiproxy at an auto-detected
// host is unreachable and turns up at another host: the containers may have
// started after Entropy, or the Podman VM's address changed.
func (a *App) redetect(ctx context.Context, unreachable bool) {
	a.mu.Lock()
	lost := a.autoPort != "" && (unreachable || a.host == nil)
	upstreamsNotFound := len(a.autoUpstreams) > 0 && a.host == nil
	due := (lost || upstreamsNotFound) && time.Since(a.lastDetect) >= RedetectInterval
	if due {
		a.lastDetect = time.Now()
	}
	port, upstreams, current := a.autoPort, a.autoUpstreams, a.host
	a.mu.Unlock()
	if !due {
		return
	}
	var c containerhost.Candidate
	var err error
	if port != "" {
		c, err = containerhost.Find(ctx, port, containerhost.Candidates(ctx))
	} else {
		c, err = containerhost.FindPort(ctx, upstreams, containerhost.Candidates(ctx))
	}
	if err != nil || (current != nil && current.Host == c.Host) {
		return
	}
	a.log.Info("container host found, syncing", "host", c.Host, "via", c.Source)
	a.Sync(ctx)
}

// ensureProxies creates or updates one Toxiproxy proxy per dependency, named
// after it. Proxies Entropy didn't declare are left alone.
func ensureProxies(ctx context.Context, tp *toxiproxy.Client, deps []config.Dependency) []string {
	existing, err := tp.Proxies(ctx)
	if err != nil {
		return []string{err.Error() + " — proxies were not created"}
	}
	var warnings []string
	for _, d := range deps {
		want := toxiproxy.Proxy{Name: d.Name, Listen: d.Listen, Upstream: d.Upstream, Enabled: true}
		p, ok := existing[d.Name]
		switch {
		case !ok:
			err = tp.CreateProxy(ctx, want)
		case !sameListen(p.Listen, d.Listen) || p.Upstream != d.Upstream:
			want.Enabled = p.Enabled
			err = tp.UpdateProxy(ctx, want)
		default:
			continue
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("proxy for %s: %s", d.Name, proxyProblem(d.Listen, err)))
		}
	}
	return warnings
}

// proxyProblem explains why a proxy couldn't be created or changed.
func proxyProblem(listen string, err error) string {
	if toxiproxy.IsPortInUse(err) {
		_, port, _ := net.SplitHostPort(listen)
		return fmt.Sprintf("port %s is already in use by another program, so the proxy can't listen there. "+
			"If a Toxiproxy container still publishes it, stop that container; or set listen: to a free port", port)
	}
	return err.Error()
}

// sameListen treats all wildcard hosts as equal: Toxiproxy reports a proxy
// created with 0.0.0.0:6379 as [::]:6379.
func sameListen(a, b string) bool {
	if a == b {
		return true
	}
	ah, ap, errA := net.SplitHostPort(a)
	bh, bp, errB := net.SplitHostPort(b)
	wildcard := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }
	return errA == nil && errB == nil && ap == bp && wildcard(ah) && wildcard(bh)
}

func (a *App) client() *toxiproxy.Client {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.tp
}

// CheckSoon asks the monitor to run a check round now instead of at the next tick.
func (a *App) CheckSoon() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// Run checks every dependency and service until ctx is done.
func (a *App) Run(ctx context.Context) {
	t := time.NewTicker(CheckInterval)
	defer t.Stop()
	for {
		a.checkAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.kick:
		}
	}
}

func (a *App) checkAll(ctx context.Context) {
	deps, err := a.store.Dependencies(ctx)
	if err != nil {
		a.log.Error("loading dependencies", "err", err)
		return
	}
	svcs, err := a.store.Services(ctx)
	if err != nil {
		a.log.Error("loading services", "err", err)
		return
	}

	tpStatus := Status{State: Reachable, CheckedAt: time.Now().UTC()}
	tp := a.client()
	proxies, tpErr := tp.Proxies(ctx)
	if tpErr == nil && a.clearPendingLeftovers(ctx, tp) {
		proxies, tpErr = tp.Proxies(ctx) // the rest of the round sees the cleared state
	}
	if tpErr != nil {
		tpStatus = Status{State: Unreachable, Detail: tpErr.Error(), CheckedAt: time.Now().UTC()}
	} else {
		proxies = a.restoreProxies(ctx, tp, deps, proxies)
		a.faults.Reapply(ctx, proxies)
	}
	a.redetect(ctx, tpErr != nil)
	a.mu.RLock()
	proxyErrs := a.proxyErrs
	a.mu.RUnlock()

	var mu sync.Mutex
	depStatus := map[string]Status{}
	svcStatus := map[string]Status{}
	var wg sync.WaitGroup
	for _, d := range deps {
		if d.Missing {
			continue
		}
		wg.Go(func() {
			a.depChecks.RLock()
			defer a.depChecks.RUnlock()
			var st Status
			if a.isVerifying(d.Name) {
				st = a.lastDepStatus(d.Name) // its check would add to the traffic being measured
			} else {
				st = checkDependency(ctx, d, proxies, tpErr, proxyErrs[d.Name], a.containerUpstream(d))
			}
			mu.Lock()
			depStatus[d.Name] = st
			mu.Unlock()
		})
	}
	if !a.anyVerifying() { // a health command could also reach the dependency being verified
		a.startHealthCommands(ctx, svcs, a.dueByInterval)
	}
	for _, s := range svcs {
		if _, ok := healthCommand(s); ok || s.Missing {
			continue
		}
		wg.Go(func() {
			st := Status{State: Reachable, CheckedAt: time.Now().UTC()}
			if err := checks.Service(ctx, s.BaseURL, s.HealthCheck); err != nil {
				st = Status{State: Unreachable, Detail: err.Error(),
					Hint: fmt.Sprintf("Start %s, or fix its baseUrl (%s) in the config file if it runs elsewhere.", s.Name, s.BaseURL), CheckedAt: st.CheckedAt}
			}
			mu.Lock()
			svcStatus[s.Name] = st
			mu.Unlock()
		})
	}
	wg.Wait()

	a.mu.Lock()
	a.tpStatus = tpStatus
	a.deps = depStatus
	a.services = svcStatus
	a.mu.Unlock()
}

// restoreProxies creates the proxies of declared dependencies that Toxiproxy
// lacks, as happens whenever its container restarts: it keeps proxies in
// memory only. Existing proxies are never changed here, only on Sync, so a
// check round can't interfere with a proxy that has a fault on it. Faults
// that were on a recreated proxy are put back by faults.Engine.Reapply.
func (a *App) restoreProxies(ctx context.Context, tp *toxiproxy.Client, deps []store.Dependency, proxies map[string]toxiproxy.Proxy) map[string]toxiproxy.Proxy {
	if proxies == nil {
		proxies = map[string]toxiproxy.Proxy{}
	}
	a.mu.RLock()
	before := a.proxyErrs
	a.mu.RUnlock()
	errs := map[string]string{}
	for _, d := range deps {
		if _, ok := proxies[d.Name]; ok || d.Missing {
			continue
		}
		p := toxiproxy.Proxy{Name: d.Name, Listen: d.Listen, Upstream: d.Upstream, Enabled: true}
		if err := tp.CreateProxy(ctx, p); err != nil {
			errs[d.Name] = proxyProblem(d.Listen, err)
			if errs[d.Name] != before[d.Name] { // it's retried every round; log each problem once
				a.log.Warn("could not create proxy", "dependency", d.Name, "err", errs[d.Name])
			}
			continue
		}
		a.log.Info("created missing proxy; Toxiproxy was probably restarted", "dependency", d.Name)
		proxies[d.Name] = p
	}
	a.mu.Lock()
	a.proxyErrs = errs
	a.mu.Unlock()
	return proxies
}

// checkDependency reports d's status. proxyErr is why its proxy couldn't be
// created, if it couldn't.
func checkDependency(ctx context.Context, d store.Dependency, proxies map[string]toxiproxy.Proxy, tpErr error, proxyErr string, container bool) Status {
	now := time.Now().UTC()
	if tpErr != nil {
		return Status{State: Unreachable, Detail: "Toxiproxy is not reachable", CheckedAt: now}
	}
	p, ok := proxies[d.Name]
	switch {
	case !ok && proxyErr != "":
		return Status{State: Unreachable, Detail: "no proxy: " + proxyErr, CheckedAt: now}
	case !ok:
		return Status{State: Unreachable, Detail: "no proxy in Toxiproxy — run Sync", CheckedAt: now}
	case !p.Enabled:
		return Status{State: FaultActive, Detail: "proxy is disabled", CheckedAt: now}
	case len(p.Toxics) > 0:
		names := make([]string, len(p.Toxics))
		for i, t := range p.Toxics {
			names[i] = t.Type
		}
		return Status{State: FaultActive, Detail: "toxics active: " + strings.Join(names, ", "), CheckedAt: now}
	}
	if err := checks.Dependency(ctx, d.Kind, d.Address, d.Redirect); err != nil {
		st := upstreamProblem(d, checks.Upstream(ctx, d.Upstream), container)
		st.Raw, st.CheckedAt = err.Error(), now
		return st
	}
	return Status{State: Reachable, CheckedAt: now}
}

// upstreamProblem explains a check through d's proxy that failed, given
// whether its upstream accepts connections (upstreamErr nil) and whether the
// upstream is a container's published port (its host is auto).
func upstreamProblem(d store.Dependency, upstreamErr error, container bool) Status {
	if upstreamErr != nil {
		hint := fmt.Sprintf("Check that %s is running and that this machine can reach %s.", d.Name, d.Upstream)
		if container {
			hint = fmt.Sprintf("Is %s's container running? Start it (e.g. podman compose up -d, or podman start <container>); Entropy finds it again within about %d s.",
				d.Name, int(RedetectInterval.Seconds()))
		}
		return Status{State: Unreachable, Detail: fmt.Sprintf("Nothing answers at %s, the real %s. The proxy is fine.", d.Upstream, d.Name), Hint: hint}
	}
	return Status{State: Unreachable,
		Detail: fmt.Sprintf("Something accepts connections at %s, but doesn't answer like %s through the proxy.", d.Upstream, d.Kind),
		Hint:   fmt.Sprintf("Check that upstream points at %s's %s port, and that kind (%s) is what runs there.", d.Name, d.Kind, d.Kind)}
}

// containerUpstream reports whether d's upstream is a container's published
// port found by auto-detection, rather than an address written in the config.
func (a *App) containerUpstream(d store.Dependency) bool {
	_, port, err := net.SplitHostPort(d.Upstream)
	if err != nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.autoPort != "" || slices.Contains(a.autoUpstreams, port)
}

type View struct {
	Name         string           `json:"name"`
	ConfigPath   string           `json:"configPath"`
	SyncedAt     time.Time        `json:"syncedAt,omitzero"`
	Status       string           `json:"status"` // ready | degraded | unreachable | checking
	ActiveFaults int              `json:"activeFaults"`
	Toxiproxy    ToxiproxyView    `json:"toxiproxy"`
	LastSync     SyncResult       `json:"lastSync"`
	Dependencies []DependencyView `json:"dependencies"`
	Services     []ServiceView    `json:"services"`
	ActiveRun    string           `json:"activeRun,omitempty"` // the id of the experiment run in progress
	// Problems say why Status isn't ready, one per thing that's down, with
	// what to do. A fault Entropy applied on purpose isn't a problem.
	Problems []Problem `json:"problems"`
}

// Problem is one thing in the environment that is down.
type Problem struct {
	Kind    string `json:"kind"`    // toxiproxy | dependency | service | config
	Subject string `json:"subject"` // the dependency's or service's name
	Detail  string `json:"detail"`
	Hint    string `json:"hint,omitempty"`
	Raw     string `json:"raw,omitempty"`
}

type ToxiproxyView struct {
	API    string `json:"api"`
	Status Status `json:"status"`
	// Builtin: Entropy runs Toxiproxy itself, as the config names no toxiproxy.api.
	Builtin bool `json:"builtin"`
	// Auto: the container host is detected, because toxiproxy.api's host is
	// auto, or (built-in) an upstream's is. Detected is the host found then,
	// nil while none answers.
	Auto     bool                     `json:"auto"`
	Detected *containerhost.Candidate `json:"detected,omitempty"`
}

type DependencyView struct {
	store.Dependency
	Status         Status   `json:"status"`
	Ready          bool     `json:"ready"`
	NotReadyReason string   `json:"notReadyReason,omitempty"`
	UsedBy         []string `json:"usedBy"`
	// Fault is the fault Entropy applied to this dependency, until it's removed.
	Fault *faults.Fault `json:"fault,omitempty"`
	// Routes is the last route check of each service that has one, by service.
	Routes    map[string]RouteCheck `json:"routes"`
	Verifying bool                  `json:"verifying"` // a route check is running now
}

type ServiceView struct {
	store.Service
	Status   Status        `json:"status"`
	Checking bool          `json:"checking"` // its health command is running now
	Commands []CommandView `json:"commands"` // replaces store.Service's commands in the JSON
}

// View assembles everything the UI shows about the environment.
func (a *App) View(ctx context.Context) (View, error) {
	env, err := a.store.Environment(ctx)
	if err != nil {
		return View{}, err
	}
	deps, err := a.store.Dependencies(ctx)
	if err != nil {
		return View{}, err
	}
	svcs, err := a.store.Services(ctx)
	if err != nil {
		return View{}, err
	}
	recent, err := a.store.RecentCommandRuns(ctx, recentRunsPerCommand)
	if err != nil {
		return View{}, err
	}

	a.mu.RLock()
	depStatus := maps.Clone(a.deps)
	svcStatus := maps.Clone(a.services)
	cmdHealth := maps.Clone(a.cmdHealth)
	running := maps.Clone(a.running)
	tpStatus := a.tpStatus
	tpView := ToxiproxyView{API: a.tp.Base(), Status: tpStatus, Builtin: a.usingBuiltin,
		Auto: a.autoPort != "" || len(a.autoUpstreams) > 0, Detected: a.host}
	lastSync := a.lastSync
	a.mu.RUnlock()

	v := View{
		Name:         env.Name,
		ConfigPath:   env.ConfigPath,
		SyncedAt:     env.SyncedAt,
		Toxiproxy:    tpView,
		LastSync:     lastSync,
		Dependencies: []DependencyView{},
		Services:     []ServiceView{},
		ActiveRun:    a.activeRunID(),
	}

	usedBy := map[string][]string{}
	var states []State
	for _, s := range svcs {
		st := statusOr(svcStatus, s.Name)
		checking := false
		if hc, ok := healthCommand(s); ok {
			st = statusOr(cmdHealth, s.Name)
			checking = running[s.Name+"/"+hc.Name]
		}
		if !s.Missing {
			states = append(states, st.State)
			for _, dep := range s.Uses {
				usedBy[dep] = append(usedBy[dep], s.Name)
			}
		}
		v.Services = append(v.Services, ServiceView{Service: s, Status: st, Checking: checking, Commands: commandViews(s, running, recent)})
	}
	active := a.faults.Active()
	routes := a.routesByDependency()
	for _, d := range deps {
		st := statusOr(depStatus, d.Name)
		dv := DependencyView{Dependency: d, Status: st, UsedBy: usedBy[d.Name], Routes: routes[d.Name], Verifying: a.isVerifying(d.Name)}
		if dv.UsedBy == nil {
			dv.UsedBy = []string{}
		}
		if dv.Routes == nil {
			dv.Routes = map[string]RouteCheck{}
		}
		if f, ok := active[d.Name]; ok {
			dv.Fault = &f
			// Shown at once, not after the next check round, and also while a flap has the proxy up.
			st = faultStatus(f, st)
			dv.Status = st
		}
		dv.Ready, dv.NotReadyReason = readiness(d, st)
		if !d.Missing {
			states = append(states, st.State)
			if st.State == FaultActive {
				v.ActiveFaults++
			}
		}
		v.Dependencies = append(v.Dependencies, dv)
	}
	v.Status = environmentStatus(tpStatus.State, states)
	v.Problems = problems(v)
	return v, nil
}

// problems lists what is down in v, Toxiproxy first since everything else
// depends on it, then dependencies, then services.
func problems(v View) []Problem {
	out := []Problem{}
	if v.LastSync.Error != "" {
		out = append(out, Problem{Kind: "config", Subject: v.ConfigPath, Detail: "The config file has problems; the last good version is in use.",
			Hint: "Fix it, then press Sync.", Raw: v.LastSync.Error})
	}
	if st := v.Toxiproxy.Status; st.State == Unreachable {
		hint := "Start it, then press Sync. If its address changed (e.g. the Podman VM's, after a reboot), edit Toxiproxy API under Settings, or use http://auto:8474 to detect it."
		if v.Toxiproxy.Builtin {
			hint = "The built-in Toxiproxy runs inside Entropy: restart Entropy."
		} else if v.Toxiproxy.Auto {
			hint = fmt.Sprintf("Start its container; Entropy looks for it again every %d s.", int(RedetectInterval.Seconds()))
		}
		out = append(out, Problem{Kind: "toxiproxy", Subject: "Toxiproxy", Detail: "Toxiproxy is not reachable at " + v.Toxiproxy.API + ".", Hint: hint, Raw: st.Detail})
		return out // every dependency check fails with it; their problems would only repeat this one
	}
	for _, d := range v.Dependencies {
		if !d.Missing && d.Status.State == Unreachable {
			out = append(out, Problem{Kind: "dependency", Subject: d.Name, Detail: d.Status.Detail, Hint: d.Status.Hint, Raw: d.Status.Raw})
		}
	}
	for _, s := range v.Services {
		if !s.Missing && s.Status.State == Unreachable {
			out = append(out, Problem{Kind: "service", Subject: s.Name, Detail: s.Status.Detail, Hint: s.Status.Hint, Raw: s.Status.Raw})
		}
	}
	return out
}

func faultStatus(f faults.Fault, checked Status) Status {
	detail := f.Type + " fault from Entropy"
	if f.Removing {
		detail = f.Type + " fault ended; removing it"
		if f.Error != "" {
			detail += " (last try: " + f.Error + ")"
		}
	}
	return Status{State: FaultActive, Detail: detail, CheckedAt: checked.CheckedAt}
}

func (a *App) lastDepStatus(name string) Status {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return statusOr(a.deps, name)
}

func statusOr(m map[string]Status, name string) Status {
	if st, ok := m[name]; ok {
		return st
	}
	return Status{State: NotChecked}
}

// readiness: the check through the proxy passes and nothing else is using the
// dependency. Until experiments exist, that means no fault is on it.
func readiness(d store.Dependency, st Status) (bool, string) {
	if d.Missing {
		return false, "Removed from the config file"
	}
	switch st.State {
	case Reachable:
		return true, ""
	case FaultActive:
		return false, "A fault is active"
	case NotChecked:
		return false, "Not checked yet"
	}
	return false, "Check failed: " + st.Detail
}

func environmentStatus(tp State, states []State) string {
	switch {
	case tp == Unreachable:
		return "unreachable"
	case tp == NotChecked || slices.Contains(states, NotChecked):
		return "checking"
	case slices.ContainsFunc(states, func(s State) bool { return s != Reachable }):
		return "degraded"
	}
	return "ready"
}
