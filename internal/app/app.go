package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/miekg/dns"
	"golang.org/x/net/netutil"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"surge-controller/internal/api"
	"surge-controller/internal/appautomation"
	"surge-controller/internal/buildinfo"
	"surge-controller/internal/cache"
	"surge-controller/internal/classifier"
	"surge-controller/internal/config"
	"surge-controller/internal/database"
	"surge-controller/internal/dhcpserver"
	"surge-controller/internal/dnsserver"
	"surge-controller/internal/events"
	"surge-controller/internal/localdns"
	"surge-controller/internal/model"
	"surge-controller/internal/notifications"
	"surge-controller/internal/remote"
	"surge-controller/internal/resolver"
	"surge-controller/internal/routing"
	"surge-controller/internal/security"
	"surge-controller/internal/softwareupdate"
	"surge-controller/internal/state"
	"surge-controller/internal/surge"
	"surge-controller/web"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type policy struct {
	mu            sync.RWMutex
	engine        *classifier.Engine
	mode          string
	overrides     []config.Override
	realIPDomains interface{ MatchAlwaysRealIP(string) (string, bool) }
}

type goRuntimeStatus struct {
	Goroutines       uint64 `json:"goroutines"`
	MaxProcs         int    `json:"max_procs"`
	HeapObjectsBytes uint64 `json:"heap_objects_bytes"`
	MemoryTotalBytes uint64 `json:"memory_total_bytes"`
	GCCycles         uint64 `json:"gc_cycles"`
	ProcessRSSBytes  uint64 `json:"process_rss_bytes,omitempty"`
	ProcessRSSError  string `json:"process_rss_error,omitempty"`
}

func currentGoRuntimeStatus() goRuntimeStatus {
	samples := []runtimemetrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	runtimemetrics.Read(samples)
	status := goRuntimeStatus{
		Goroutines:       samples[0].Value.Uint64(),
		MaxProcs:         runtime.GOMAXPROCS(0),
		HeapObjectsBytes: samples[1].Value.Uint64(),
		MemoryTotalBytes: samples[2].Value.Uint64(),
		GCCycles:         samples[3].Value.Uint64(),
	}
	rss, err := processRSSBytes()
	if err != nil {
		status.ProcessRSSError = err.Error()
	} else {
		status.ProcessRSSBytes = rss
	}
	return status
}

func (p *policy) update(mode string, overrides []config.Override) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
	p.overrides = append([]config.Override{}, overrides...)
	sort.SliceStable(p.overrides, func(i, j int) bool {
		a, b := p.overrides[i], p.overrides[j]
		if a.Match != b.Match {
			return a.Match == "exact"
		}
		return len(a.Domain) > len(b.Domain)
	})
	p.engine.Cache.FlushReason("全局模式或域名覆盖已更新")
}
func (p *policy) Classify(ctx context.Context, q model.DNSQueryContext) (model.DecisionResult, error) {
	name, e := model.NormalizeDomain(q.Question.Name)
	if e != nil {
		return model.DecisionResult{}, e
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	result := func(d model.Decision, source string) model.DecisionResult {
		return model.DecisionResult{Decision: d, Confidence: model.Certain, Domain: name, ClientIP: q.ClientIP, Source: source, CreatedAt: time.Now()}
	}
	if p.realIPDomains != nil {
		if pattern, ok := p.realIPDomains.MatchAlwaysRealIP(name); ok {
			d := result(model.Direct, "surge-always-real-ip")
			d.MatchedRule = "always-real-ip = " + pattern
			d.Reason = "Matched Surge always-real-ip; querying configured real DNS upstreams without Surge evaluation"
			return d, nil
		}
	}
	if p.mode == "force-surge" {
		return result(model.Surge, "manual-mode"), nil
	}
	for _, o := range p.overrides {
		if !o.Enabled {
			continue
		}
		d, _ := model.NormalizeDomain(o.Domain)
		match := name == d
		if o.Match == "suffix" {
			match = match || strings.HasSuffix(name, "."+d)
		}
		if match {
			return result(o.Decision, "override"), nil
		}
	}
	return p.engine.Classify(ctx, q)
}

type Runtime struct {
	decisionMu                                       sync.Mutex
	decisionRevision                                 decisionRevision
	decisionScope                                    string
	responseScope                                    string
	pendingDecisions                                 *decisionCacheSnapshot
	responseOptimisticStats                          cache.OptimisticStats
	routingMu                                        sync.RWMutex
	pfMu                                             sync.Mutex
	routingWake                                      chan struct{}
	hosts                                            *localdns.Resolver
	closeOnce                                        sync.Once
	closeErr                                         error
	routingCloseOnce                                 sync.Once
	routingCloseErr                                  error
	faultMu                                          sync.RWMutex
	cancel                                           context.CancelFunc
	done                                             chan struct{}
	dispatcher                                       *dnsserver.Dispatcher
	clientHostnames                                  atomic.Pointer[clientHostnames]
	ctx                                              context.Context
	engine                                           *classifier.Engine
	adapter                                          *surge.Adapter
	real                                             *resolver.Real
	surgeResponses                                   *resolver.Real
	policyResolvers                                  []*resolver.Real
	wire                                             *resolver.WireTransport
	server                                           *dnsserver.Server
	pf                                               *dnsserver.PF
	pfLease                                          pfLease
	pfRules                                          string
	machine                                          *state.Machine
	health                                           *state.Health
	routes                                           *routing.Manager
	policy                                           *policy
	fault                                            string
	settings                                         config.Document
	started                                          time.Time
	previousQueries                                  atomic.Uint64
	queryRate                                        atomic.Uint64
	realQueries, realErrors, fakeQueries, fakeErrors atomic.Uint64
	latency                                          [8]atomic.Uint64
	latencySum                                       atomic.Uint64
}

type pfLease interface {
	ReconcilePF(context.Context, string) (bool, error)
	ReplacePF(context.Context, string) error
	Close() error
}
type App struct {
	dhcp                  *dhcpserver.Service
	notificationAnomalies notifications.AnomalyMonitor
	notificationSampleMu  sync.Mutex
	surgeRecovery         surge.Recovery
	queryRateBits         atomic.Uint64
	notifications         *notifications.Manager
	notificationCancel    context.CancelFunc
	notificationDone      chan struct{}
	cachePersistMu        sync.Mutex
	savedCacheDigest      [32]byte
	responsePersistMu     sync.Mutex
	savedResponseDigest   [32]byte
	dnsCounters           dnsserver.Counters
	clientStatistics      *dnsserver.ClientStatistics
	clientPersistError    atomic.Pointer[string]
	dnsMonitoring         *dnsserver.Monitoring
	monitorPersistError   atomic.Pointer[string]
	domainPersistMu       sync.Mutex
	domainViewValid       bool
	domainViewVersion     uint64
	domainViewSource      string
	domainViewRows        []dnsserver.DNSDomainCount
	domainViewStats       *dnsserver.DNSDomainStatistics
	statsCancel           context.CancelFunc
	statsDone             chan struct{}
	queryRateDone         chan struct{}
	ruleTests             chan struct{}
	lockFile              *os.File
	eventRetention        atomic.Int64
	logLevel              slog.LevelVar
	mu                    sync.RWMutex
	transition            sync.Mutex
	saveMu                sync.Mutex
	applied               config.Document
	application           ApplicationStatus
	applyWake             chan struct{}
	applyCancel           context.CancelFunc
	applyDone             chan struct{}
	config                config.Document
	runtime               *Runtime
	store                 *database.Store
	bus                   *events.Bus
	security              *security.Manager
	remote                *remote.Manager
	control               *api.API
	ctx                   context.Context
	dir                   string
	webChanged            chan struct{}
	closing               atomic.Bool
}

const managementRecoveryAddress = "127.0.0.1:1055"

func Open(ctx context.Context, path string) (*App, error) {
	store, e := database.Open(path)
	if e != nil {
		return nil, e
	}
	lock, e := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		store.Close()
		return nil, e
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		lock.Close()
		store.Close()
		return nil, errors.New("another Controller owns this database")
	}
	opened := false
	defer func() {
		if !opened {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			_ = lock.Close()
		}
	}()
	d, e := store.Load(ctx)
	if e != nil {
		store.Close()
		return nil, e
	}
	if e = store.Save(ctx, d); e != nil {
		store.Close()
		return nil, e
	}
	var counters dnsserver.CounterSnapshot
	if e = store.LoadStatistics(ctx, "dns", &counters); e != nil {
		store.Close()
		return nil, fmt.Errorf("load DNS statistics: %w", e)
	}
	a := &App{ruleTests: make(chan struct{}, 2), lockFile: lock, config: d, applied: d, applyWake: make(chan struct{}, 1), applyDone: make(chan struct{}), store: store, bus: events.New(), security: security.New(d.Settings.Security), ctx: ctx, dir: filepath.Dir(path), webChanged: make(chan struct{}, 1)}
	if os.Geteuid() == 0 && filepath.Clean(path) == "/var/db/surge-controller/controller.sqlite" {
		if err := a.security.RestoreUpdateSessions(); err != nil {
			slog.Warn("Update session handoff could not be restored", "error", err)
		}
	}
	a.dnsCounters.Restore(counters)
	var clients dnsserver.ClientStatsSnapshot
	if e = store.LoadStatistics(ctx, "dns_clients", &clients); e != nil {
		store.Close()
		return nil, fmt.Errorf("load client statistics: %w", e)
	}
	a.clientStatistics = dnsserver.NewClientStatistics(4096)
	if e = a.clientStatistics.Restore(clients); e != nil {
		store.Close()
		return nil, fmt.Errorf("restore client statistics: %w", e)
	}

	var monitoring dnsserver.DNSMonitoringSnapshot
	if e = store.LoadStatistics(ctx, "dns_monitoring", &monitoring); e != nil {
		store.Close()
		return nil, fmt.Errorf("load DNS monitoring: %w", e)
	}
	a.dnsMonitoring = dnsserver.NewMonitoring(monitoring)
	if e = a.saveDNSMonitoring(a.dnsMonitoring.Snapshot()); e != nil {
		slog.Error("DNS monitoring history initialization failed", "error", e)
	}
	a.remote = remote.New(func() []config.Backend { return a.Configuration().Settings.RemoteBackends })
	a.eventRetention.Store(int64(d.Settings.Logging.EventRetention))
	a.setLogging(d.Settings.Logging.Level)
	notificationCtx, notificationCancel := context.WithCancel(ctx)
	a.notificationCancel = notificationCancel
	a.notificationDone = make(chan struct{})
	a.notifications = notifications.New(a.event)
	go func() { defer close(a.notificationDone); a.notifications.Run(notificationCtx) }()
	a.control = &api.API{Service: a, Store: a.store, Bus: a.bus, SoftwareUpdates: softwareupdate.New(ctx, path, a.security.SaveUpdateSessions), AppAutomation: appautomation.New(path)}
	go a.control.RunRouteFeedScheduler(ctx)
	go a.control.RunUpdateScheduler(ctx)
	var savedDecisions decisionCacheSnapshot
	if err := store.LoadDecisionCache(ctx, &savedDecisions); err != nil {
		// Cache corruption must not prevent management or fallback DNS startup.
		slog.Warn("Saved decision cache could not be loaded; starting empty", "error", err)
		savedDecisions = decisionCacheSnapshot{}
	}
	var rt *Runtime
	var savedResponses responseCacheSnapshot
	if err := store.LoadStatistics(ctx, "response_cache", &savedResponses); err != nil {
		slog.Warn("Saved response cache could not be loaded; starting empty", "error", err)
		savedResponses = responseCacheSnapshot{}
	}
	if d.Settings.Security.TLSCert != "" {
		_, e = tls.LoadX509KeyPair(d.Settings.Security.TLSCert, d.Settings.Security.TLSKey)
	}
	if e == nil {
		rt, e = a.build(d, &savedDecisions, &savedResponses)
	}
	if e != nil {
		original := e
		if previous, loadErr := store.LoadActiveConfiguration(ctx); loadErr == nil && previous.Version != 0 {
			if restored, restoreErr := a.build(previous, &savedDecisions, &savedResponses); restoreErr == nil {
				rt, e = restored, nil
				a.mu.Lock()
				a.applied = previous
				a.security.Update(previous.Settings.Security)
				a.application = ApplicationStatus{Revision: 1, State: "failed", Error: original.Error()}
				a.mu.Unlock()
			}
		}
	}
	if e != nil {
		a.notificationCancel()
		<-a.notificationDone
		store.Close()
		return nil, e
	}
	a.mu.Lock()
	a.runtime = rt
	a.mu.Unlock()
	a.dhcp = dhcpserver.NewService(store)
	if err := a.dhcp.Apply(ctx, a.applied.Settings.DHCP); err != nil {
		a.application = ApplicationStatus{Revision: 1, State: "failed", Error: err.Error()}
		a.event("ERROR", "dhcp_start_failed", err.Error())
	}
	a.reportDHCPWarnings()
	// Keep an existing last-working listener checkpoint until Serve confirms
	// the desired management address can actually bind.
	if previous, loadErr := store.LoadActiveConfiguration(ctx); loadErr == nil && previous.Version == 0 {
		if e := store.SaveActiveConfiguration(ctx, a.applied); e != nil {
			slog.Error("Active configuration checkpoint failed", "error", e)
		}
	}
	applyCtx, applyCancel := context.WithCancel(ctx)
	a.applyCancel = applyCancel
	go a.runConfigurationWorker(applyCtx)
	statsCtx, statsCancel := context.WithCancel(context.Background())
	a.statsCancel = statsCancel
	a.statsDone = make(chan struct{})
	a.queryRateDone = make(chan struct{})
	go a.sampleQueryRate(statsCtx)
	go a.persistStatistics(statsCtx, counters)
	opened = true
	a.event("INFO", "startup", "Controller management service started")
	return a, nil
}
func (a *App) event(severity, kind, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ev, e := a.store.Event(ctx, severity, kind, message, int(a.eventRetention.Load()))
	if e != nil {
		slog.Error("operational event persistence failed")
		return
	}
	a.bus.Publish(ev)
	level := slog.LevelInfo
	if severity == "WARNING" {
		level = slog.LevelWarn
	} else if severity == "ERROR" || severity == "CRITICAL" {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "controller event", "severity", severity, "kind", kind, "message", message)
}
func (a *App) Configuration() config.Document {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.config.Clone()
}
func (a *App) build(d config.Document, saved *decisionCacheSnapshot, responses *responseCacheSnapshot) (*Runtime, error) {
	return a.buildRuntime(d, saved, responses, nil, false, false)
}

func (a *App) buildRuntime(d config.Document, saved *decisionCacheSnapshot, responses *responseCacheSnapshot, preserved *routing.Manager, syncPeers bool, swapAPI bool) (rt *Runtime, err error) {
	if err = d.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(a.ctx)
	rt = &Runtime{ctx: ctx, cancel: cancel, done: make(chan struct{}), routingWake: make(chan struct{}, 1), settings: d, started: time.Now(), machine: state.New(d.Settings.Health, d.Settings.General.Mode), health: state.NewHealth(d.Settings.Health.Successes, d.Settings.Health.Failures)}
	failed := true
	// Error returns assign nil to the named result. Keep the allocated runtime
	// separately so partial initialization is cleaned up without panicking.
	defer func(cleanup *Runtime) {
		if failed {
			cancel()
			if cleanup.server != nil {
				cleanup.server.Close()
			}
			if cleanup.pfLease != nil {
				_ = cleanup.pfLease.Close()
			}
			if cleanup.pf != nil {
				_ = cleanup.pf.Close()
			}
			if cleanup.routes != nil && preserved == nil {
				_ = cleanup.routes.Close(context.Background())
			}
			if cleanup.surgeResponses != nil {
				cleanup.surgeResponses.Close()
			}
			if cleanup.real != nil {
				cleanup.real.Close()
			}
			for _, upstream := range cleanup.policyResolvers {
				upstream.Close()
			}
			if cleanup.engine != nil {
				cleanup.engine.Close()
			}
		}
	}(rt)
	s := d.Settings
	cli, err := surge.NewCLI(s.Surge.CLIPath, time.Duration(s.Cache.TimeoutMS)*time.Millisecond)
	if err != nil {
		// Surge absence must not take down management or fallback DNS. Run
		// still attempts the real executable and reports the health failure.
		cli = &surge.CLI{Path: s.Surge.CLIPath, Timeout: time.Duration(s.Cache.TimeoutMS) * time.Millisecond}
	}
	cli.UserName = s.Surge.UserName
	fakeWire, _ := resolver.NewWireTransport(&net.Dialer{Timeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond}, time.Duration(s.DNS.TimeoutMS)*time.Millisecond)
	rt.adapter, err = surge.New(cli, fakeWire, resolver.ResolverEndpoint{Protocol: "udp", Address: s.Surge.DNS, Enabled: true})
	if err != nil {
		return nil, err
	}
	rt.engine, err = classifier.New(ctx, rt.adapter, classifier.Config{CacheEnabled: s.Cache.DecisionsEnabled, Decisions: s.Cache.Decisions, Optimistic: s.Cache.Optimistic, OptimisticIdleRefresh: s.Cache.OptimisticIdleRefresh, ExpireDecisions: s.Cache.ExpireDecisions, TrustDirect: s.Surge.TrustDirect, Capacity: s.Cache.Capacity, Workers: s.Cache.Workers, QueueSize: s.Cache.Queue, Timeout: time.Duration(s.Cache.TimeoutMS) * time.Millisecond, DirectTTL: time.Duration(s.Cache.DirectTTLSeconds) * time.Second, SurgeTTL: time.Duration(s.Cache.SurgeTTLSeconds) * time.Second, UnknownTTL: time.Duration(s.Cache.UnknownTTLSeconds) * time.Second, ErrorTTL: time.Duration(s.Cache.ErrorTTLSeconds) * time.Second})
	if err != nil {
		return nil, err
	}
	if saved != nil {
		rt.engine.Cache.RestoreOptimisticStats(saved.OptimisticStats)
	}
	rt.policy = &policy{engine: rt.engine, realIPDomains: rt.adapter}
	rt.policy.update(s.General.Mode, d.Overrides)
	rt.decisionScope = decisionCacheScope(d)
	rt.responseScope = responseCacheScope(d)
	if saved != nil && (saved.Version == 1 || saved.Version == 2) && saved.Scope == rt.decisionScope && saved.Digest != "" {
		copy := *saved
		rt.pendingDecisions = &copy
	}
	rt.hosts = localdns.New(d.Hosts)
	maxFakeTTL := uint32(s.Health.GraceSeconds)
	rt.dispatcher = &dnsserver.Dispatcher{AAAAFallback: s.DNS.AAAAFallback, IPv6Status: rt.adapter, SharedCounters: &a.dnsCounters, Local: rt.hosts, RealIPDomains: rt.adapter, FakeTTLMax: &maxFakeTTL, Classifier: rt.policy, Surge: &observedSurge{SurgeAdapter: rt.adapter, rt: rt}, Gate: rt.machine, FakeIssuer: rt.machine, History: dnsserver.NewHistory(s.Logging.HistoryCapacity, s.Logging.QueryHistory && s.Logging.LogDomains), ClientStatistics: a.clientStatistics}
	rt.previousQueries.Store(a.dnsCounters.Queries.Load())
	rt.dispatcher.Monitoring = a.dnsMonitoring
	rt.dispatcher.ClientPolicies = clientPolicies(s.DNS.Clients)
	for _, p := range s.Surge.FakePrefixes {
		rt.dispatcher.FakePrefixes = append(rt.dispatcher.FakePrefixes, netip.MustParsePrefix(p))
	}
	realCapacity := s.Cache.ResponseCapacity
	if s.Cache.ResponseCacheEnabled() && s.Cache.Upstreams["surge://"+s.Surge.DNS].CacheEnabled() {
		// Share the existing global response budget instead of adding a full pool.
		surgeCapacity := max(1, s.Cache.ResponseCapacity/2)
		realCapacity = max(1, s.Cache.ResponseCapacity-surgeCapacity)
		rt.surgeResponses, err = resolver.NewReal(&surgeResponseTransport{rt: rt}, []resolver.ResolverEndpoint{{Protocol: "udp", Address: s.Surge.DNS, Enabled: true}}, false, surgeCapacity,
			resolver.OptimisticOptions{SourceIdentity: "surge://" + s.Surge.DNS, PartitionByClient: true,
				Scope:        func() (uint64, bool) { gate := rt.machine.Snapshot(); return gate.Generation, gate.AllowFakeIP },
				CacheEnabled: s.Cache.ResponsesEnabled, Policies: s.Cache.Upstreams, Context: ctx, Enabled: s.Cache.OptimisticResponses, IdleRefresh: s.Cache.OptimisticResponseIdleRefresh,
				Timeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond, Workers: s.Cache.Workers})
		if err != nil {
			return nil, err
		}
	}
	parse := func(v string) netip.Addr { ip, _ := netip.ParseAddr(v); return ip }
	s4, s6 := parse(s.DNS.Source4), parse(s.DNS.Source6)
	for _, source := range []netip.Addr{s4, s6} {
		if source.IsValid() {
			rt.dispatcher.ForbiddenClients = append(rt.dispatcher.ForbiddenClients, source)
		}
	}
	if s.DNS.EgressInterface == "" {
		rt.fault = "Configure a pinned DNS egress interface/source before enabling DNS"
		rt.restoreResponses(responses)
	} else {
		dial, e := resolver.NewPinnedDialer(s.DNS.EgressInterface, s4, s6, time.Duration(s.DNS.TimeoutMS)*time.Millisecond, s.DNS.SourcePortFirst, s.DNS.SourcePortLast)
		if e != nil {
			return nil, e
		}
		rt.wire, _ = resolver.NewWireTransport(dial, time.Duration(s.DNS.TimeoutMS)*time.Millisecond)
		rt.real, err = resolver.NewReal(rt.wire, s.DNS.Upstreams, s.DNS.PreserveOriginal, realCapacity, resolver.OptimisticOptions{CacheEnabled: s.Cache.ResponsesEnabled, Policies: s.Cache.Upstreams, Context: ctx, Enabled: s.Cache.OptimisticResponses, IdleRefresh: s.Cache.OptimisticResponseIdleRefresh, Timeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond, Workers: s.Cache.Workers})
		if err != nil {
			return nil, err
		}
		rt.dispatcher.Real = &observedReal{real: rt.real, rt: rt}
		policyPools := 0
		for _, rule := range s.DNS.PolicyUpstreams {
			if rule.Enabled {
				policyPools++
				if rule.Fallback == "upstreams" {
					policyPools++
				}
			}
		}
		for _, rule := range s.DNS.PolicyUpstreams {
			if !rule.Enabled {
				continue
			}
			capacity := max(1, s.Cache.ResponseCapacity/max(1, policyPools))
			upstream, e := resolver.NewReal(rt.wire, rule.Upstreams, false, capacity, resolver.OptimisticOptions{CacheEnabled: s.Cache.ResponsesEnabled, Policies: s.Cache.Upstreams, Context: ctx, Enabled: s.Cache.OptimisticResponses, IdleRefresh: s.Cache.OptimisticResponseIdleRefresh, Timeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond, Workers: s.Cache.Workers})
			if e != nil {
				return nil, e
			}
			rt.policyResolvers = append(rt.policyResolvers, upstream)
			binding := dnsserver.PolicyDNSBinding{Field: rule.Field, Policy: rule.Policy, Resolver: &observedReal{real: upstream, rt: rt}, Fallback: rule.Fallback, AttemptTimeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond}
			if rule.Fallback == "upstreams" {
				backup, err := resolver.NewReal(rt.wire, rule.FallbackUpstreams, false, capacity, resolver.OptimisticOptions{CacheEnabled: s.Cache.ResponsesEnabled, Policies: s.Cache.Upstreams, Context: ctx, Enabled: s.Cache.OptimisticResponses, IdleRefresh: s.Cache.OptimisticResponseIdleRefresh, Timeout: time.Duration(s.DNS.TimeoutMS) * time.Millisecond, Workers: s.Cache.Workers})
				if err != nil {
					return nil, err
				}
				rt.policyResolvers = append(rt.policyResolvers, backup)
				binding.FallbackResolver = &observedReal{real: backup, rt: rt}
			}
			rt.dispatcher.PolicyDNS = append(rt.dispatcher.PolicyDNS, binding)
		}
		// Restore before opening listeners: a request during startup can use the
		// retained response while its bounded background refresh runs.
		rt.restoreResponses(responses)
		ingresses := []dnsserver.Ingress{}
		for _, b := range s.DNS.Listeners {
			ingresses = append(ingresses, dnsserver.Ingress{Bind: netip.MustParseAddrPort(b)})
		}
		if s.DNS.InterceptionEnabled {
			rt.pf, err = dnsserver.OpenPF()
			if err != nil {
				return nil, err
			}
			for _, b := range s.DNS.Transparent {
				ingresses = append(ingresses, dnsserver.Ingress{Bind: netip.MustParseAddrPort(b), Intercepted: true, Lookup: rt.pf})
			}
		}
		sc := dnsserver.DefaultServerConfig()
		sc.QueryTimeout = dnsQueryTimeout(s)
		sc.ResponseBarrier = rt.machine
		rt.server, err = dnsserver.Listen(ctx, ingresses, sc, func(ctx context.Context, q model.DNSQueryContext, msg *dns.Msg) *dns.Msg {
			begin := time.Now()
			reply := rt.dispatcher.Dispatch(ctx, q, msg)
			elapsed := time.Since(begin)
			rt.latencySum.Add(uint64(elapsed))
			for i, b := range []time.Duration{time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 500 * time.Millisecond, time.Second, time.Duration(1<<63 - 1)} {
				if elapsed <= b {
					rt.latency[i].Add(1)
				}
			}
			return reply
		})
		if err != nil {
			return nil, err
		}
		if s.DNS.InterceptionEnabled {
			pc := interceptionPFConfig(d)
			rt.pfRules, err = pc.Rules()
			if err != nil {
				return nil, err
			}
			rt.pfLease, err = dnsserver.LoadPF(ctx, pc, a.dir)
			if err != nil {
				return nil, err
			}
		}
	}
	if preserved != nil {
		// DNS construction has succeeded. Commit peer/route changes only now,
		// while the previous monitor is stopped and the next has not started.
		if syncPeers {
			if err := preserved.SyncPeers(ctx, d); err != nil {
				return nil, fmt.Errorf("BGP neighbor update failed: %w", err)
			}
		}
		preserved.UpdateDocument(d)
		if swapAPI {
			preserved.ReplaceAPI(ctx, d)
		}
		rt.routes = preserved
	} else {
		rt.routes = routing.New(a.ctx, d, func(severity, message string) { a.event(severity, "routing", message) })
	}
	rt.configureClientHostnames(s.Logging.ProbeHostnames, s.DNS.Clients, a.clientStatistics)
	failed = false
	go a.monitor(ctx, rt)
	return rt, nil
}

// Each resolution stage receives its own bounded window so a timed-out primary
// cannot consume the backup's budget. Classification retains its existing limit.
func dnsQueryTimeout(s config.Settings) time.Duration {
	stages := 1
	for _, rule := range s.DNS.PolicyUpstreams {
		if rule.Enabled && rule.Fallback != "" && rule.Fallback != "none" {
			stages = 2
			break
		}
	}
	return time.Duration(stages*s.DNS.TimeoutMS+s.Cache.TimeoutMS) * time.Millisecond
}

type observedReal struct {
	real *resolver.Real
	rt   *Runtime
}

func (o *observedReal) Resolve(ctx context.Context, r model.ResolveRequest) (*dns.Msg, error) {
	o.rt.realQueries.Add(1)
	m, e := o.real.Resolve(ctx, r)
	if e != nil {
		o.rt.realErrors.Add(1)
	}
	return m, e
}

type observedSurge struct {
	model.SurgeAdapter
	rt *Runtime
}

func (o *observedSurge) ResolveFakeIP(ctx context.Context, m *dns.Msg) (*dns.Msg, error) {
	o.rt.fakeQueries.Add(1)
	r, e := o.SurgeAdapter.ResolveFakeIP(ctx, m)
	if e != nil {
		o.rt.fakeErrors.Add(1)
	}
	return r, e
}

func (a *App) monitor(ctx context.Context, rt *Runtime) {
	defer close(rt.done)
	s := rt.settings.Settings
	interval := time.Duration(s.Health.IntervalMS) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	previousState := ""
	rateAt := time.Now()
	lastPeers := ""
	lastPFError := ""
	for {
		begin := time.Now()
		pfReady := true
		rt.pfMu.Lock()
		if rt.pfLease != nil {
			pfCtx, pfCancel := context.WithTimeout(ctx, 3*time.Second)
			restored, pfErr := rt.pfLease.ReconcilePF(pfCtx, rt.pfRules)
			pfCancel()
			pfReady = pfErr == nil
			if restored {
				a.event("WARNING", "pf_recovered", "PF transparent DNS rules disappeared unexpectedly and were restored / PF 透明 DNS 规则意外消失，已自动恢复")
			}
			if pfErr != nil {
				rt.SetFault("PF anchor unavailable")
				if pfErr.Error() != lastPFError {
					a.event("ERROR", "pf_recovery", "PF transparent DNS rules could not be restored / PF 透明 DNS 规则无法恢复："+pfErr.Error())
					lastPFError = pfErr.Error()
				}
			} else {
				if rt.Fault() == "PF anchor unavailable" {
					rt.SetFault("")
				}
				lastPFError = ""
			}
		}
		rt.pfMu.Unlock()
		restart := a.activeConfiguration().Settings.Surge.Restart.Effective()
		probeTimeout := time.Duration(s.DNS.TimeoutMS)*time.Millisecond + time.Second
		if restart.Enabled && len(restart.Groups)+len(restart.Nodes) > 0 {
			probeTimeout = max(probeTimeout, time.Duration(restart.ProbeTimeoutMS)*time.Millisecond)
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		type probe struct {
			name    string
			ok      bool
			latency time.Duration
		}
		results := make(chan probe, 21)
		var surgeDNSAvailable atomic.Bool
		var surgeDNSLatency time.Duration
		var wg sync.WaitGroup
		run := func(name string, fn func() bool) {
			wg.Add(1)
			go func() { defer wg.Done(); t := time.Now(); results <- probe{name, fn(), time.Since(t)} }()
		}
		run("Surge CLI", func() bool {
			snapshot, e := rt.adapter.Refresh(probeCtx)
			reason, restored := rt.observeDecisionRevision(snapshot, e)
			if reason != "" {
				a.event("INFO", "cache_invalidation", reason)
			}
			if restored > 0 {
				a.event("INFO", "cache_restore", fmt.Sprintf("已恢复 %d 条持久化决策缓存", restored))
			}
			if reason != "" || restored > 0 {
				if err := a.saveDecisionCache(); err != nil {
					slog.Error("Decision cache persistence failed", "error", err)
				}
				if err := a.saveResponseCache(); err != nil {
					slog.Error("Response cache persistence failed", "error", err)
				}
			}
			return e == nil
		})
		run("Surge Fake-IP DNS", func() bool {
			q := new(dns.Msg)
			q.SetQuestion(dns.Fqdn(s.Health.ProbeDomain), dns.TypeA)
			r, e := rt.adapter.ResolveFakeIP(probeCtx, q)
			surgeDNSAvailable.Store(surge.DNSAvailable(r, e))
			if e != nil || r == nil || r.Rcode != dns.RcodeSuccess {
				return false
			}
			found := false
			for _, rr := range r.Answer {
				if v, ok := rr.(*dns.A); ok {
					addr, _ := netip.AddrFromSlice(v.A)
					valid := false
					for _, p := range rt.dispatcher.FakePrefixes {
						valid = valid || p.Contains(addr.Unmap())
					}
					if !valid {
						return false
					}
					found = true
				}
			}
			return found
		})
		run("Real DNS", func() bool {
			if rt.wire == nil {
				return false
			}
			q := new(dns.Msg)
			q.SetQuestion(dns.Fqdn(s.Health.ProbeDomain), dns.TypeA)
			for _, ep := range s.DNS.Upstreams {
				if !ep.Enabled {
					continue
				}
				r, e := rt.wire.Exchange(probeCtx, ep, q)
				if e == nil && r != nil && !dnsserver.ContainsFakeAddress(r, rt.dispatcher.FakePrefixes) && (r.Rcode == dns.RcodeSuccess || r.Rcode == dns.RcodeNameError) {
					return true
				}
			}
			return false
		})
		run("Database", func() bool { return a.store.DB.PingContext(probeCtx) == nil })
		run("Surge API", func() bool {
			if s.Surge.APIURL == "" {
				return true
			}
			return surge.ProbeAPI(probeCtx, s.Surge.APIURL, s.Surge.APIToken)
		})
		if restart.Enabled {
			for _, target := range appendTargets(restart) {
				target := target
				run(target.name, func() bool {
					targetCtx, targetCancel := context.WithTimeout(probeCtx, time.Duration(restart.ProbeTimeoutMS)*time.Millisecond)
					defer targetCancel()
					_, err := surge.ProbePolicy(targetCtx, rt.adapter.Runner, restart.ProbeURL, target.policy)
					return err == nil
				})
			}
		}

		wg.Wait()
		close(results)
		up := map[string]bool{}
		rawChecks := map[string]bool{}
		for p := range results {
			if p.name == "Surge Fake-IP DNS" {
				surgeDNSLatency = p.latency
			}
			rawChecks[p.name] = p.ok
			up[p.name] = rt.health.Observe(p.name, p.ok, p.latency, "component probe failed")
		}
		cancel()
		rawChecks["Surge DNS"] = surgeDNSAvailable.Load()
		if restart.Enabled && restart.DNS {
			rt.health.Observe("Surge DNS", surgeDNSAvailable.Load(), surgeDNSLatency, "Surge DNS resolver unavailable")
		} else {
			rt.health.Remove("Surge DNS")
		}
		a.observeSurgeRecovery(ctx, rt, restart, rawChecks)
		for _, component := range rt.health.Values() {
			if strings.HasPrefix(component.Name, "Surge group ") || strings.HasPrefix(component.Name, "Surge node ") {
				if _, selected := rawChecks[component.Name]; !selected {
					rt.health.Remove(component.Name)
				}
			}
		}
		if s.Surge.APIURL == "" {
			rt.health.Disabled("Surge API")
		}
		// The optional API is not a prerequisite when CLI integration is used.
		// Disabled resets its health counters, so it cannot converge to UP.
		surgeReady := up["Surge CLI"] && (s.Surge.APIURL == "" || up["Surge API"])
		controller := rt.server != nil
		dnsReady := controller
		if rt.server != nil {
			select {
			case <-rt.server.Errors():
				dnsReady = false
				rt.SetFault("DNS listener failed")
			default:
			}
			if rt.Fault() != "" {
				dnsReady = false
			}
			if iface, e := net.InterfaceByName(s.DNS.EgressInterface); e != nil || iface.Flags&net.FlagUp == 0 {
				controller = false
			} else {
				addresses, _ := iface.Addrs()
				for _, source := range []string{s.DNS.Source4, s.DNS.Source6} {
					if source == "" {
						continue
					}
					assigned := false
					for _, value := range addresses {
						if prefix, e := netip.ParsePrefix(value.String()); e == nil && prefix.Addr().Unmap().String() == source {
							assigned = true
						}
					}
					if !assigned {
						controller = false
					}
				}
			}
		}
		rt.health.Observe("Controller", controller, time.Since(begin), "controller ingress/egress unavailable")
		rt.health.Observe("DNS listener", dnsReady, 0, "DNS listeners unavailable")
		rt.health.Observe("Transparent DNS", !s.DNS.InterceptionEnabled || dnsReady && rt.pfLease != nil && pfReady, 0, "transparent listener/PF unavailable")
		if !s.DNS.InterceptionEnabled {
			rt.health.Disabled("Transparent DNS")
		}
		rt.routingMu.Lock()
		if rt.routes.NextHop4ProbeDue(time.Now()) {
			address, err := surge.ReadVMNextHop4(ctx, rt.adapter.Runner)
			rt.routes.ObserveNextHop4(address, err, time.Now().UTC())
		}
		nextHopReady := rt.routes.NextHop4Ready()
		if !nextHopReady {
			rt.machine.SuspendRouting()
			rt.machine.DrainResponses()
		}
		preCtx, preCancel := context.WithTimeout(ctx, 2*time.Second)
		preReady, _ := rt.routes.Refresh(preCtx)
		preCancel()
		plan := rt.machine.Step(time.Now(), state.Input{Controller: controller || rt.server == nil && rt.Fault() != "", DNS: dnsReady, Surge: surgeReady && nextHopReady, FakeIP: up["Surge Fake-IP DNS"], Routes: preReady})
		routeCtx, routeCancel := context.WithTimeout(ctx, 2*time.Second)
		if !plan.KeepSurgeRoutes {
			rt.machine.DrainResponses()
			rt.routes.ApplyNextHop4()
		}
		controllerReady := controller && dnsReady && up["Database"]
		dnsRealReady := dnsReady && up["Real DNS"]
		e := rt.routes.Reconcile(routeCtx, rt.routes.Desired(controllerReady, dnsRealReady, plan.KeepSurgeRoutes))
		apiErr := rt.routes.ReconcileAPI(routeCtx, rt.routes.DesiredAPI(controllerReady, dnsRealReady, plan.KeepSurgeRoutes))
		ready, _ := rt.routes.Refresh(routeCtx)
		routeCancel()
		peers := rt.routes.Status()
		engineOK := peers.Enabled && e == nil && peers.LastError == ""
		rt.health.Observe("BGP engine", engineOK, 0, "BGP disabled or not ready")
		rt.health.Observe("Fake-IP routing", ready, 0, "selected Fake-IP routing backend is not ready")
		if s.DNS.InterceptionEnabled {
			rt.health.Observe("DNS interception routing", peers.DNSInterceptionReady, 0, "selected DNS interception routing backend is not ready")
		} else {
			rt.health.Disabled("DNS interception routing")
		}
		if !peers.BGPRequested {
			rt.health.Disabled("BGP engine")
		}
		if peers.APIRequested {
			rt.health.Observe("Routing API", peers.API.Enabled && peers.API.LastError == "" && apiErr == nil, 0, "router API backend is not ready")
		} else {
			rt.health.Disabled("Routing API")
		}
		for _, p := range peers.Peers {
			rt.health.Observe("BGP peer "+p.Address, p.State == "ESTABLISHED", 0, "BGP session unavailable")
		}
		peerStates := []string{}
		for _, p := range peers.Peers {
			peerStates = append(peerStates, p.Address+"="+p.State)
		}
		sort.Strings(peerStates)
		peerJSON, _ := json.Marshal(peerStates)
		if string(peerJSON) != lastPeers {
			a.event("INFO", "bgp_peer", "BGP peer state changed")
			lastPeers = string(peerJSON)
		}
		plan = rt.machine.Step(time.Now(), state.Input{Controller: controller || rt.server == nil && rt.Fault() != "", DNS: dnsReady, Surge: surgeReady && nextHopReady, FakeIP: up["Surge Fake-IP DNS"], Routes: ready})
		rt.routingMu.Unlock()
		if plan.State != previousState {
			a.event("INFO", "system_state", "System state: "+plan.State)
			previousState = plan.State
		}
		if time.Since(rateAt) >= time.Minute {
			current := rt.dispatcher.Statistics().Queries.Load()
			previous := rt.previousQueries.Swap(current)
			rt.queryRate.Store(current - previous)
			rateAt = time.Now()
		}
		if a.notifications != nil && ctx.Err() == nil {
			document := a.activeConfiguration()
			values := rt.health.Values()
			activePeers := map[string]bool{}
			for _, peer := range document.Peers {
				if peer.Enabled {
					activePeers["BGP peer "+peer.Address] = true
				}
			}
			filtered := values[:0]
			for _, value := range values {
				if strings.HasPrefix(value.Name, "BGP peer ") && (!document.Settings.Routing.UsesBGP() || !document.Settings.BGP.Enabled || !activePeers[value.Name]) {
					continue
				}
				filtered = append(filtered, value)
			}
			a.notifications.Observe(document.Settings.Notifications, append(filtered, a.notificationAnomalies.Snapshot()...))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-rt.routingWake:
		}
	}
}

func (rt *Runtime) close(ctx context.Context, waitTTL bool) error {
	dnsErr := rt.stopDNS(ctx, waitTTL)
	rt.routingCloseOnce.Do(func() { rt.routingCloseErr = rt.routes.Close(context.Background()) })
	return errors.Join(dnsErr, rt.routingCloseErr)
}

func (rt *Runtime) stopDNS(ctx context.Context, waitTTL bool) error {
	rt.closeOnce.Do(func() { rt.closeErr = rt.shutdownDNS(ctx, waitTTL) })
	return rt.closeErr
}

func (rt *Runtime) shutdownDNS(ctx context.Context, waitTTL bool) error {
	expiry := rt.machine.Stop()
	rt.cancel()
	rt.stopClientHostnames()
	if rt.server != nil {
		rt.server.Close()
	}
	<-rt.done
	rt.machine.DrainResponses()
	rt.routingMu.Lock()
	defer rt.routingMu.Unlock()
	var routingErr error
	reconcile := func(keepFake bool) {
		routeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		routingErr = errors.Join(routingErr, rt.routes.ReconcileAll(routeCtx, false, false, keepFake))
	}
	keepFake := waitTTL && time.Now().Before(expiry)
	reconcile(keepFake)
	if keepFake {
		// DNS listeners are now down: withdraw their Controller/DNS bindings
		// immediately while keeping previously issued Fake-IP paths until expiry.
		// A disconnected management caller does not interrupt safety cleanup.
		timer := time.NewTimer(time.Until(expiry))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		reconcile(false)
	}

	e := routingErr
	if rt.pfLease != nil {
		if pe := rt.pfLease.Close(); e == nil {
			e = pe
		}
	}
	if rt.pf != nil {
		_ = rt.pf.Close()
	}
	if rt.surgeResponses != nil {
		rt.surgeResponses.Close()
	}
	if rt.real != nil {
		rt.real.Close()
	}
	for _, upstream := range rt.policyResolvers {
		upstream.Close()
	}
	rt.engine.Close()
	return e
}
func (a *App) activateConfiguration(ctx context.Context, d config.Document) (resultErr error) {
	d = d.Clone()
	a.transition.Lock()
	defer a.transition.Unlock()
	if a.closing.Load() {
		return errors.New("Controller is stopping")
	}
	if e := d.Validate(); e != nil {
		a.event("CRITICAL", "configuration_rejected", "Configuration rejected by safety validation")
		return e
	}
	old := a.activeConfiguration()
	impact := configurationChanges(old, d)
	if a.dhcp != nil && (!reflect.DeepEqual(old.Settings.DHCP, d.Settings.DHCP) || a.dhcp.Snapshot().State == "failed") {
		if err := a.dhcp.Apply(a.ctx, d.Settings.DHCP); err != nil {
			return err
		}
		a.reportDHCPWarnings()
		defer func() {
			if resultErr != nil {
				if err := a.dhcp.Apply(a.ctx, old.Settings.DHCP); err != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("restore DHCP: %w", err))
				}
			}
		}()
	}
	if impact.DNS && d.Settings.DNS.InterceptionEnabled {
		// Check access before stopping working DNS. Opening the state device does
		// not install PF rules; the normal build still owns the eventual lease.
		pf, e := dnsserver.OpenPF()
		if e != nil {
			if errors.Is(e, os.ErrPermission) {
				return errors.New("透明 DNS 需要管理员权限：请在状态栏菜单安装网络后台服务后重新应用；已保存配置尚未生效")
			}
			return errors.New("无法访问系统 PF 设备，透明 DNS 未启用；已保存配置尚未生效")
		}
		_ = pf.Close()
	}
	webChange := d.Settings.General.WebListen != old.Settings.General.WebListen || d.Settings.Security.TLSCert != old.Settings.Security.TLSCert || d.Settings.Security.TLSKey != old.Settings.Security.TLSKey
	if webChange {
		if d.Settings.Security.TLSCert != "" {
			if _, e := tls.LoadX509KeyPair(d.Settings.Security.TLSCert, d.Settings.Security.TLSKey); e != nil {
				return errors.New("management TLS certificate/key could not be loaded")
			}
		}
		if d.Settings.General.WebListen != old.Settings.General.WebListen && d.Settings.General.WebListen != managementRecoveryAddress {
			listener, e := net.Listen("tcp", d.Settings.General.WebListen)
			if e != nil {
				return errors.New("management address cannot be bound")
			}
			_ = listener.Close()
		}
	}
	if impact.DNS {
		a.mu.RLock()
		previous := a.runtime
		a.mu.RUnlock()
		// Preserve valid classification decisions across DNS-only restarts. Build
		// checks the scope, and the monitor verifies Surge's revision before reuse.
		decisions := previous.decisionSnapshot()
		var retained *routing.Manager
		var stopErr error
		bgpWanted := d.Settings.Routing.UsesBGP() && d.Settings.BGP.Enabled
		if !impact.BGP && (!bgpWanted || previous.routes.HasBGPSpeaker()) {
			retained = previous.routes
			stopErr = previous.stopDNS(ctx, true)
		} else {
			stopErr = previous.close(ctx, true)
		}
		responses := previous.responseSnapshot(false)
		var next *Runtime
		e := stopErr
		if e == nil {
			next, e = a.buildRuntime(d, &decisions, &responses, retained, impact.Peers, impact.API)
		}
		if e != nil {
			restored, re := a.buildRuntime(old, &decisions, &responses, retained, false, false)
			if re == nil {
				a.mu.Lock()
				a.runtime = restored
				a.mu.Unlock()
				return fmt.Errorf("DNS 配置无法启用，已恢复原配置；原因：%v", e)
			}
			return fmt.Errorf("DNS 配置无法启用，恢复也失败；启用失败：%v；恢复失败：%v", e, re)
		}
		a.mu.Lock()
		a.runtime = next
		a.applied = d
		a.mu.Unlock()
	} else {
		if impact.Interception && d.Settings.DNS.InterceptionEnabled {
			rt := a.runtime
			rules, err := interceptionPFConfig(d).Rules()
			if err != nil {
				return err
			}
			rt.pfMu.Lock()
			if rt.pfLease == nil {
				err = errors.New("transparent DNS PF lease is unavailable")
			} else if rules != rt.pfRules {
				err = rt.pfLease.ReplacePF(ctx, rules)
				if err == nil {
					rt.pfRules = rules
				}
			}
			if err != nil {
				rt.SetFault("PF anchor unavailable")
			}
			rt.pfMu.Unlock()
			if err != nil {
				return fmt.Errorf("DNS interception rules could not be applied: %w", err)
			}
		}
		if impact.Routes {
			rt := a.runtime
			rt.routingMu.Lock()
			bgpWanted := d.Settings.Routing.UsesBGP() && d.Settings.BGP.Enabled
			canReuse := !impact.BGP && (!bgpWanted || rt.routes.HasBGPSpeaker())
			if canReuse {
				if impact.Gate {
					if e := rt.suspendRouting(ctx, old.Settings.Routing.Effective().FakeIPBackend == "bgp"); e != nil {
						rt.routingMu.Unlock()
						return e
					}
				}
				if impact.Peers {
					if e := rt.routes.SyncPeers(ctx, d); e != nil {
						rt.routingMu.Unlock()
						return fmt.Errorf("BGP neighbor update failed: %w", e)
					}
				}
				if impact.API {
					rt.routes.ReplaceAPI(ctx, d)
				}
				rt.routes.UpdateDocument(d)
				rt.routingMu.Unlock()
				select {
				case rt.routingWake <- struct{}{}:
				default:
				}
			} else {
				if e := rt.suspendRouting(ctx, old.Settings.Routing.Effective().FakeIPBackend == "bgp"); e != nil {
					rt.routingMu.Unlock()
					return e
				}
				if e := rt.routes.Close(context.Background()); e != nil {
					rt.routingMu.Unlock()
					return errors.New("old BGP backend could not be released; DNS remains running")
				}
				next := routing.New(a.ctx, d, func(severity, message string) { a.event(severity, "routing", message) })
				a.mu.Lock()
				rt.routes = next
				a.mu.Unlock()
				rt.routingMu.Unlock()
			}
		}
		clientsChanged := !reflect.DeepEqual(old.Settings.DNS.Clients, d.Settings.DNS.Clients)
		if clientsChanged {
			a.runtime.dispatcher.SetClientPolicies(clientPolicies(d.Settings.DNS.Clients))
		}
		if old.Settings.Logging.ProbeHostnames != d.Settings.Logging.ProbeHostnames || clientsChanged && d.Settings.Logging.ProbeHostnames {
			a.runtime.configureClientHostnames(d.Settings.Logging.ProbeHostnames, d.Settings.DNS.Clients, a.clientStatistics)
		}
		a.runtime.dispatcher.History.Configure(d.Settings.Logging.HistoryCapacity, d.Settings.Logging.QueryHistory && d.Settings.Logging.LogDomains)
		a.mu.Lock()
		a.applied = d
		a.runtime.dispatcher.SetAAAAFallback(d.Settings.DNS.AAAAFallback)
		hostsChanged := !reflect.DeepEqual(old.Hosts, d.Hosts)
		policyChanged := old.Settings.General.Mode != d.Settings.General.Mode || !reflect.DeepEqual(old.Overrides, d.Overrides)
		if hostsChanged || policyChanged {
			a.runtime.decisionMu.Lock()
			a.runtime.pendingDecisions = nil
			a.runtime.decisionScope = decisionCacheScope(d)
		}
		if hostsChanged {
			a.runtime.hosts.Update(d.Hosts)
		}
		if policyChanged {
			a.runtime.policy.update(d.Settings.General.Mode, d.Overrides)
		} else if hostsChanged {
			a.runtime.engine.Cache.FlushReason("本地 DNS 条目已更新")
		}
		if hostsChanged || policyChanged {
			a.runtime.decisionMu.Unlock()
		}
		if responseCacheScope(old) != responseCacheScope(d) {
			a.runtime.decisionMu.Lock()
			a.runtime.responseScope = responseCacheScope(d)
			for _, pool := range a.runtime.responsePools() {
				pool.Cache.FlushReason("DNS 查询配置已更新")
			}
			a.runtime.decisionMu.Unlock()
		}
		if old.Settings.General.Mode != d.Settings.General.Mode {
			a.runtime.machine.SetMode(d.Settings.General.Mode)
		}
		a.mu.Unlock()
	}
	if !reflect.DeepEqual(old.Settings.Security, d.Settings.Security) {
		a.security.Update(d.Settings.Security)
	}
	a.eventRetention.Store(int64(d.Settings.Logging.EventRetention))
	a.setLogging(d.Settings.Logging.Level)
	if err := a.saveDecisionCache(); err != nil {
		slog.Error("Configuration applied, but decision cache persistence failed", "error", err)
	}
	a.event("INFO", "configuration", "Configuration applied")
	if err := a.saveResponseCache(); err != nil {
		slog.Error("Configuration applied, but response cache persistence failed", "error", err)
	}
	return nil
}
func (a *App) View(ctx context.Context, key string) (any, error) {
	a.mu.RLock()
	rt := a.runtime
	application := a.application
	mode := a.config.Settings.General.Mode
	hostnameDeviceOnly := a.applied.Settings.Logging.HostnameDeviceOnly
	var manager *routing.Manager
	if rt != nil {
		manager = rt.routes
	}
	a.mu.RUnlock()
	if rt == nil {
		return nil, errors.New("runtime unavailable")
	}
	clientStatistics := dnsserver.ClientStatsSnapshot{Clients: []dnsserver.ClientStats{}}
	if (key == "status" || key == "dns/clients") && rt.dispatcher != nil && rt.dispatcher.ClientStatistics != nil {
		clientStatistics = rt.dispatcher.ClientStatistics.Snapshot()
		if names := rt.clientHostnames.Load(); names != nil {
			names.decorate(&clientStatistics, hostnameDeviceOnly)
		}
	}
	if e := a.clientPersistError.Load(); e != nil {
		clientStatistics.StorageError = *e
	}
	switch key {
	case "dhcp/status":
		if a.dhcp == nil {
			return nil, errors.New("DHCP service unavailable")
		}
		return a.dhcp.Snapshot(), nil
	case "configuration/status":
		return application, nil
	case "status":
		p := rt.machine.Plan()
		return map[string]any{"dhcp_server": true, "software": buildinfo.Current(), "go_runtime": currentGoRuntimeStatus(), "online_update": true, "remote_credential_origin_binding": true, "fast_configuration_save": true, "notification_anomaly_alerts": true, "selective_cache_policies": true, "cache_controls": true, "surge_response_cache": true, "notification_alerts": a.notificationAnomalies.Snapshot(), "configuration_application": application, "mode": mode, "state": p.State, "fake_ip_enabled": p.AllowFakeIP, "queries_per_minute": rt.queryRate.Load(), "queries_per_second": math.Float64frombits(a.queryRateBits.Load()), "surge_restart": a.surgeRecovery.Status(), "counters": rt.dispatcher.Statistics().Snapshot(), "client_statistics": clientStatistics, "dns_monitoring": a.dnsMonitoring.View(), "dns_monitoring_history": a.monitoringHistoryStatus(), "cache": map[string]any{"decision": rt.engine.Cache.Stats(), "response": responseCacheStats(rt)}, "warning": rt.Fault(), "uptime_seconds": int(time.Since(rt.started).Seconds())}, nil
	case "health":
		values := rt.health.Values()
		sort.Slice(values, func(i, j int) bool { return values[i].Name < values[j].Name })
		return values, nil
	case "dns/queries":
		return rt.dispatcher.History.Records(), nil
	case "dns/clients":
		return clientStatistics, nil
	case "dns/cache":
		return a.cacheViewLocked(rt, 0, 1000, "", ""), nil
	case "surge/hosts":
		select {
		case a.ruleTests <- struct{}{}:
			defer func() { <-a.ruleTests }()
		default:
			return nil, errors.New("Surge reader capacity exhausted")
		}
		return surge.ReadHosts(ctx, rt.adapter.Runner)
	case "surge/status":
		snapshot, observed := rt.adapter.Snapshot()
		return map[string]any{"snapshot": snapshot, "next_hop4": manager.NextHop4(), "observed_at": observed, "fresh": snapshot.Digest != "" && time.Since(observed) <= rt.adapter.MaxSnapshotAge}, nil
	case "bgp/status", "routing/status":
		return manager.Status(), nil
	}
	return nil, errors.New("unknown view")
}
func (a *App) CacheView(ctx context.Context, offset, limit int, domain, decision string) (any, error) {
	a.mu.RLock()
	rt := a.runtime
	a.mu.RUnlock()
	if rt == nil {
		return nil, errors.New("runtime unavailable")
	}
	return a.cacheViewLocked(rt, offset, limit, domain, decision), nil
}
func (a *App) cacheViewLocked(rt *Runtime, offset, limit int, domain, decision string) any {
	rt.decisionMu.Lock()
	pending := rt.pendingDecisions != nil
	rt.decisionMu.Unlock()
	rows, total := rt.engine.Cache.Page(offset, limit, func(d model.DecisionResult) bool {
		return (domain == "" || strings.Contains(d.Domain, strings.ToLower(domain))) && (decision == "" || string(d.Decision) == decision)
	})
	responseStats := responseCacheStats(rt)
	return map[string]any{"response_stats": responseStats, "stats": rt.engine.Cache.Stats(), "entries": rows, "total": total, "offset": offset, "limit": limit, "capacity": rt.settings.Settings.Cache.Capacity, "ttl": rt.settings.Settings.Cache, "restoration_pending": pending}
}

func responseCacheStats(rt *Runtime) map[string]any {
	responseEntries, responsePending := 0, 0
	var responseHits, responseMisses, responseEvictions uint64
	rt.decisionMu.Lock()
	optimistic := rt.responseOptimisticStats.Clone()
	rt.decisionMu.Unlock()
	groups := make(map[string]cache.GroupStats)
	for key, s := range optimistic.ByGroup {
		groups[key] = cache.GroupStats{OptimisticHits: s.Hits, OptimisticCompared: s.Compared, OptimisticMismatches: s.Mismatches}
	}
	optimisticHits, optimisticCompared, optimisticMismatches := optimistic.Hits, optimistic.Compared, optimistic.Mismatches
	for _, upstream := range rt.responsePools() {
		if upstream != nil {
			stats := upstream.Cache.Stats()
			for key, s := range stats.Groups {
				cache.AddGroupStats(groups, key, s)
			}
			responseEntries += stats.Entries
			responsePending += stats.StaleEntries
			responseHits += stats.Hits
			responseMisses += stats.Misses
			responseEvictions += stats.Evictions
			optimisticHits += stats.OptimisticHits
			optimisticCompared += stats.OptimisticCompared
			optimisticMismatches += stats.OptimisticMismatches
		}
	}
	return map[string]any{
		"groups":                groups,
		"entries":               responseEntries,
		"stale_entries":         responsePending,
		"hits":                  responseHits,
		"misses":                responseMisses,
		"evictions":             responseEvictions,
		"capacity":              rt.settings.Settings.Cache.ResponseCapacity,
		"optimistic_hits":       optimisticHits,
		"optimistic_compared":   optimisticCompared,
		"optimistic_mismatches": optimisticMismatches,
	}
}
func (a *App) Flush(ctx context.Context, domain string) error {
	a.transition.Lock()
	defer a.transition.Unlock()
	if a.closing.Load() {
		return errors.New("Controller is stopping")
	}
	if domain != "" {
		var err error
		domain, err = model.NormalizeDomain(domain)
		if err != nil {
			return err
		}
	}
	a.notificationSampleMu.Lock()
	defer a.notificationSampleMu.Unlock()
	a.mu.RLock()
	rt := a.runtime
	rt.decisionMu.Lock()
	if domain == "" {
		rt.engine.Cache.FlushReason("用户手动清理全部决策缓存")
		rt.pendingDecisions = nil
	} else {
		if e := rt.engine.FlushDomain(domain); e != nil {
			rt.decisionMu.Unlock()
			a.mu.RUnlock()
			return e
		}
		if pending := rt.pendingDecisions; pending != nil {
			kept := make([]decisionRecord, 0, len(pending.Entries))
			for _, record := range pending.Entries {
				if record.Key.Domain != domain {
					kept = append(kept, record)
				}
			}
			pending.Entries = kept
		}
	}
	rt.responseOptimisticStats = cache.OptimisticStats{}
	rt.decisionMu.Unlock()
	for _, upstream := range rt.responsePools() {
		upstream.Cache.Flush()
		upstream.Cache.ResetOptimisticStats()
	}
	rt.engine.Cache.ResetOptimisticStats()
	a.notificationAnomalies.ResetCaches()
	a.mu.RUnlock()
	if err := a.saveDecisionCache(); err != nil {
		return err
	}
	if err := a.saveResponseCache(); err != nil {
		return err
	}
	a.event("INFO", "cache_flush", "DNS caches invalidated")
	return nil
}
func (a *App) Test(ctx context.Context, body json.RawMessage) (any, error) {
	select {
	case a.ruleTests <- struct{}{}:
		defer func() { <-a.ruleTests }()
	default:
		return nil, errors.New("rule tester capacity exhausted")
	}
	var input struct {
		Domain   string `json:"domain"`
		ClientIP string `json:"client_ip"`
		Protocol string `json:"protocol"`
		Port     uint16 `json:"port"`
	}
	if json.Unmarshal(body, &input) != nil {
		return nil, errors.New("invalid rule test input")
	}
	domain, e := model.NormalizeDomain(input.Domain)
	client, ce := netip.ParseAddr(input.ClientIP)
	if e != nil || ce != nil || input.Port == 0 || (input.Protocol != "tcp" && input.Protocol != "udp") {
		return nil, errors.New("domain, client IP, TCP/UDP and valid port required")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	rt := a.runtime
	explain, e := rt.adapter.ExplainConnection(ctx, domain, client, input.Protocol, input.Port)
	if e != nil {
		return nil, e
	}
	decision, de := rt.policy.Classify(ctx, model.DNSQueryContext{ClientIP: client, Question: dns.Question{Name: domain, Qtype: dns.TypeA, Qclass: dns.ClassINET}})
	if de != nil {
		return nil, errors.New("DNS classification unavailable")
	}
	return map[string]any{"match": explain, "decision": decision, "dns_behavior": decision.Decision, "context": input, "fake_ip_allowed": rt.machine.Snapshot().AllowFakeIP}, nil
}

func (a *App) Metrics() string {
	a.mu.RLock()
	rt := a.runtime
	var manager *routing.Manager
	if rt != nil {
		manager = rt.routes
	}
	a.mu.RUnlock()
	if rt == nil {
		return ""
	}
	c := rt.dispatcher.Statistics().Snapshot()
	decisionStats := rt.engine.Cache.Stats()
	bs := manager.Status()
	values := map[string]uint64{"dns_queries_total": c.Queries, "dns_direct_total": c.Direct, "dns_surge_total": c.Surge, "dns_reject_total": c.Reject, "dns_intercepted_total": c.Intercepted, "dns_direct_addressed_total": c.Addressed, "decision_cache_hits_total": decisionStats.Hits, "decision_cache_misses_total": decisionStats.Misses, "fake_ip_queries_total": rt.fakeQueries.Load(), "fake_ip_errors_total": rt.fakeErrors.Load(), "real_dns_queries_total": rt.realQueries.Load(), "real_dns_errors_total": rt.realErrors.Load(), "bgp_routes_announced": uint64(bs.Advertised), "surge_rule_match_errors_total": rt.engine.RuleErrors.Load()}
	response := responseCacheStats(rt)
	values["decision_cache_optimistic_hits_total"] = decisionStats.OptimisticHits
	values["decision_cache_optimistic_compared_total"] = decisionStats.OptimisticCompared
	values["decision_cache_optimistic_mismatches_total"] = decisionStats.OptimisticMismatches
	for _, field := range []string{"optimistic_hits", "optimistic_compared", "optimistic_mismatches"} {
		values["response_cache_"+field+"_total"] = response[field].(uint64)
	}
	var b strings.Builder
	keys := []string{}
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %d\n", k, values[k])
	}
	writeCacheGroupMetrics(&b, "decision_cache", "decision", decisionStats.Groups)
	writeCacheGroupMetrics(&b, "response_cache", "upstream", response["groups"].(map[string]cache.GroupStats))
	for _, p := range bs.Peers {
		v := 0
		if p.State == "ESTABLISHED" {
			v = 1
		}
		fmt.Fprintf(&b, "bgp_session_up{peer=%q} %d\n", p.Address, v)
	}
	fmt.Fprintf(&b, "surge_rule_match_duration_seconds_sum %f\nsurge_rule_match_duration_seconds_count %d\n", float64(rt.engine.RuleDurationNS.Load())/float64(time.Second), rt.engine.RuleQueries.Load())
	current := rt.machine.Plan().State
	for _, s := range []string{state.Starting, state.Recovering, state.Healthy, state.SurgeDegraded, state.DirectFallback, state.Stopping} {
		v := 0
		if s == current {
			v = 1
		}
		fmt.Fprintf(&b, "controller_state{state=%q} %d\n", s, v)
	}
	for i, bound := range []string{"0.001", "0.005", "0.01", "0.05", "0.1", "0.5", "1", "+Inf"} {
		fmt.Fprintf(&b, "dns_query_duration_seconds_bucket{le=%q} %d\n", bound, rt.latency[i].Load())
	}
	fmt.Fprintf(&b, "dns_query_duration_seconds_sum %f\ndns_query_duration_seconds_count %d\n", float64(rt.latencySum.Load())/float64(time.Second), rt.latency[7].Load())

	clientStorageHealthy := 1
	if a.clientPersistError.Load() != nil {
		clientStorageHealthy = 0
	}
	fmt.Fprintf(&b, "dns_client_statistics_storage_healthy %d\n", clientStorageHealthy)
	monitoring := a.dnsMonitoring.Snapshot()
	dnsserver.AttachMonitoringDomains(&monitoring, monitoring.Observations, dnsserver.MonitoringFilter{})
	domainContext, cancelDomains := context.WithTimeout(context.Background(), 2*time.Second)
	domainRows, domainStats, domainErr := a.domainStatistics(domainContext, "")
	cancelDomains()
	if domainErr == nil {
		fmt.Fprintln(&b, "dns_monitor_domain_statistics_available 1")
		if domainStats != nil {
			fmt.Fprintf(&b, "dns_monitor_domain_statistics_started_timestamp_seconds %d\ndns_monitor_domain_requests_total %d\ndns_monitor_domain_unrecorded_total %d\n", domainStats.StartedAt.Unix(), domainStats.Completed, domainStats.Unrecorded)
		}
		for _, domain := range domainRows {
			if domain.Rest {
				fmt.Fprintf(&b, "dns_monitor_domain_remaining_total %d\n", domain.Queries)
				continue
			}
			fmt.Fprintf(&b, "dns_monitor_domain_completed_total{domain=%q,other=%q} %d\n", domain.Domain, strconv.FormatBool(domain.Other), domain.Queries)
		}
	} else {
		fmt.Fprintln(&b, "dns_monitor_domain_statistics_available 0")
	}

	fmt.Fprintf(&b, "dns_monitor_dimensions_completed_total %d\ndns_monitor_dimensions_overflow_total %d\n", monitoring.DimensionCompleted, monitoring.DimensionOverflow)
	fmt.Fprintf(&b, "dns_monitor_received_total %d\ndns_monitor_completed_total %d\ndns_monitor_unconfirmed_total %d\ndns_monitor_in_flight %d\n", monitoring.Received, monitoring.Completed, monitoring.Unconfirmed, monitoring.InFlight)
	for _, flow := range monitoring.Flows {
		fmt.Fprintf(&b, "dns_monitor_flow_total{ingress=%q,destination=%q} %d\n", flow.Ingress, flow.Destination, flow.Queries)
	}
	for _, policy := range monitoring.Policies {
		fmt.Fprintf(&b, "dns_monitor_policy_total{policy=%q,final_policy=%q,destination=%q,other=%q} %d\n", policy.Policy, policy.FinalPolicy, policy.Destination, strconv.FormatBool(policy.Other), policy.Queries)
	}
	for _, src := range monitoring.Sources {
		fmt.Fprintf(&b, "dns_monitor_source_received_total{source=%q} %d\ndns_monitor_source_completed_total{source=%q} %d\n", src.Source, src.Counts.Received, src.Source, src.Counts.Completed)
		for _, flow := range src.Counts.Flows {
			fmt.Fprintf(&b, "dns_monitor_source_flow_total{source=%q,ingress=%q,destination=%q} %d\n", src.Source, flow.Ingress, flow.Destination, flow.Queries)
		}
		for _, policy := range src.Counts.Policies {
			fmt.Fprintf(&b, "dns_monitor_source_policy_total{source=%q,policy=%q,final_policy=%q,destination=%q,other=%q} %d\n", src.Source, policy.Policy, policy.FinalPolicy, policy.Destination, strconv.FormatBool(policy.Other), policy.Queries)
		}
	}
	healthy := 1
	if a.monitorPersistError.Load() != nil {
		healthy = 0
	}
	fmt.Fprintf(&b, "dns_monitor_history_storage_healthy %d\n", healthy)
	for _, code := range sortedMonitoringKeys(monitoring.ResponseCodes) {
		fmt.Fprintf(&b, "dns_monitor_response_total{rcode=%q} %d\n", code, monitoring.ResponseCodes[code])
	}
	for _, decision := range sortedMonitoringKeys(monitoring.Decisions) {
		fmt.Fprintf(&b, "dns_monitor_decision_total{decision=%q} %d\n", decision, monitoring.Decisions[decision])
	}
	fmt.Fprintf(&b, "dns_monitor_duration_seconds_sum %f\ndns_monitor_duration_seconds_count %d\n", monitoring.LatencyMS/1000, monitoring.Completed)
	return b.String()
}
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/management/relay/", a.remote)
	mux.Handle("/api/", a.control.Handler())
	mux.Handle("/metrics", a.control.Handler())
	mux.Handle("/", web.Handler())
	requests := make(chan struct{}, 128)
	bounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- struct{}{}:
			defer func() { <-requests }()
			mux.ServeHTTP(w, r)
		default:
			http.Error(w, "management request capacity exhausted", 503)
		}
	})
	return a.security.Wrap(bounded)
}
func (rt *Runtime) Fault() string { rt.faultMu.RLock(); defer rt.faultMu.RUnlock(); return rt.fault }
func (rt *Runtime) SetFault(message string) {
	rt.faultMu.Lock()
	defer rt.faultMu.Unlock()
	rt.fault = message
}
func (a *App) Serve(ctx context.Context) error {
	previous := a.activeConfiguration().Settings
	// Configuration applied before the initial listener needs no restart.
	select {
	case <-a.webChanged:
	default:
	}
	for {
		c := a.activeConfiguration().Settings
		listener, e := net.Listen("tcp", c.General.WebListen)
		if e != nil {
			if c.General.WebListen == previous.General.WebListen {
				checkpoint, loadErr := a.store.LoadActiveConfiguration(ctx)
				if loadErr != nil || checkpoint.Version == 0 || checkpoint.Settings.General.WebListen == c.General.WebListen {
					return e
				}
				previous = checkpoint.Settings
			}
			a.transition.Lock()
			a.mu.Lock()
			a.applied.Settings.General.WebListen = previous.General.WebListen
			a.applied.Settings.Security.TLSCert = previous.Security.TLSCert
			a.applied.Settings.Security.TLSKey = previous.Security.TLSKey
			if a.application.Revision == 0 {
				a.application.Revision = 1
			}
			a.application.State = "failed"
			a.application.Error = "Management address failed; previous listener restored"
			fallback := a.applied.Clone()
			a.mu.Unlock()
			_ = a.store.SaveActiveConfiguration(context.Background(), fallback)
			a.transition.Unlock()
			a.event("CRITICAL", "management_bind", "Management address failed; previous listener restored")
			continue
		}
		if c.Security.TLSCert != "" {
			if _, tlsErr := tls.LoadX509KeyPair(c.Security.TLSCert, c.Security.TLSKey); tlsErr != nil {
				listener.Close()
				return tlsErr
			}
		}
		bound := a.activeConfiguration()
		bound.Settings.General.WebListen = c.General.WebListen
		bound.Settings.Security.TLSCert, bound.Settings.Security.TLSKey = c.Security.TLSCert, c.Security.TLSKey
		checkpointCtx, checkpointCancel := context.WithTimeout(ctx, 2*time.Second)
		if err := a.store.SaveActiveConfiguration(checkpointCtx, bound); err != nil {
			slog.Warn("Management checkpoint failed", "error", err)
		}
		checkpointCancel()
		listener = netutil.LimitListener(listener, 256)
		server := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
		result := make(chan error, 1)
		go func() {
			if c.Security.TLSCert != "" {
				result <- server.ServeTLS(listener, c.Security.TLSCert, c.Security.TLSKey)
			} else {
				result <- server.Serve(listener)
			}
		}()
		slog.Info("management ready", "address", c.General.WebListen)
		a.control.SoftwareUpdates.MarkReady()
		var recoveryListener net.Listener
		var recoveryServer *http.Server
		if c.General.WebListen != managementRecoveryAddress {
			var recoveryErr error
			recoveryListener, recoveryErr = net.Listen("tcp", managementRecoveryAddress)
			if recoveryErr != nil {
				slog.Warn("local management recovery listener unavailable", "address", managementRecoveryAddress, "error", recoveryErr)
			} else {
				recoveryListener = netutil.LimitListener(recoveryListener, 64)
				recoveryServer = &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
				go func() {
					if serveErr := recoveryServer.Serve(recoveryListener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
						slog.Error("local management recovery listener stopped", "error", serveErr)
					}
				}()
				slog.Info("local management recovery ready", "address", managementRecoveryAddress)
			}
		}
		restart := false
		select {
		case <-ctx.Done():
		case <-a.webChanged:
			restart = true
		case e = <-result:
			if errors.Is(e, http.ErrServerClosed) {
				e = nil
			}
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = server.Shutdown(shutdown)
		// Shutdown can run before the Serve goroutine registers the listener.
		// Close our listener explicitly so a fast restart cannot leak the port.
		_ = listener.Close()
		if recoveryServer != nil {
			_ = recoveryServer.Shutdown(shutdown)
			_ = recoveryListener.Close()
		}
		cancel()
		if !restart {
			return e
		}
		previous = c
	}
}
func (a *App) Close() error {
	a.closing.Store(true)
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	if a.applyCancel != nil {
		a.applyCancel()
		<-a.applyDone
	}
	if a.remote != nil {
		a.remote.Close()
	}
	a.transition.Lock()
	defer a.transition.Unlock()
	if a.dhcp != nil {
		a.dhcp.Close()
	}
	a.mu.Lock()
	rt := a.runtime
	a.mu.Unlock()
	var runtimeErr error
	if rt != nil {
		runtimeErr = rt.close(context.Background(), false)
	}
	// DNS workers have drained before the final snapshot is written. Join the
	// periodic writer so an older snapshot cannot overwrite this final value.
	var statsErr error
	if a.statsCancel != nil {
		a.statsCancel()
		<-a.statsDone
		if a.queryRateDone != nil {
			<-a.queryRateDone
		}
		statsErr = errors.Join(a.saveDNSStatistics(a.dnsCounters.Snapshot()), a.saveDNSMonitoring(a.dnsMonitoring.Snapshot()), a.saveClientStatistics())
	}
	cacheErr := a.saveDecisionCache()
	responseErr := a.saveResponseCache()
	if a.notificationCancel != nil {
		a.notificationCancel()
		<-a.notificationDone
	}
	if runtimeErr != nil {
		a.event("CRITICAL", "shutdown_cleanup", "Controller stopped; managed route/PF cleanup requires inspection")
	} else {
		a.event("INFO", "shutdown", "Controller stopped; managed routing resources released; external static routes unchanged")
	}
	e := errors.Join(runtimeErr, statsErr, cacheErr, responseErr, a.store.Close())
	if a.lockFile != nil {
		_ = syscall.Flock(int(a.lockFile.Fd()), syscall.LOCK_UN)
		_ = a.lockFile.Close()
	}
	return e
}
func (a *App) setLogging(level string) {
	v := slog.LevelInfo
	switch level {
	case "debug":
		v = slog.LevelDebug
	case "warn":
		v = slog.LevelWarn
	case "error":
		v = slog.LevelError
	}
	a.logLevel.Set(v)
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: &a.logLevel})))
}
func Run(ctx context.Context, path string, listen ...string) (err error) {
	absolute, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	a, e := Open(ctx, absolute)
	if e != nil {
		return e
	}
	defer func() { err = errors.Join(err, a.Close()) }()
	if len(listen) > 0 && listen[0] != "" {
		d := a.Configuration()
		d.Settings.General.WebListen = listen[0]
		if e = a.Apply(ctx, d); e != nil {
			return e
		}
	}
	return a.Serve(ctx)
}
