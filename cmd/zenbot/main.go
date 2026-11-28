package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"zenbot/internal/command"
	"zenbot/internal/config"
	"zenbot/internal/core"
	"zenbot/internal/factory"
	"zenbot/internal/listener"
	"zenbot/internal/listener/message"
	"zenbot/internal/listener/snapshot"
	"zenbot/internal/model"
	"zenbot/internal/profiling"
	"zenbot/internal/repository/sqlite"
	"zenbot/internal/transport"
)

type lifecycleEngine struct{ e *core.EngineImpl }

func newRoomSnapshotEngineOptions(c *config.Config, lifecycleErrors chan<- error, reply snapshot.ReplySink, profiler *profiling.Profiler) factory.EngineOptions {
	transportConfig := transport.Config{Profiler: profiler}
	if c != nil {
		transportConfig.URL = c.WebsocketUrl
	}
	registry := snapshot.NewTemporarySessionRegistry()
	sessions := factory.NewCoordinatedSessionFactory(transportConfig, registry, nil)
	coordinator := snapshot.NewRoomSnapshotCoordinator(sessions, reply, func(raw string) (snapshot.Snapshot, error) { return snapshot.Parse(raw, false) }, 30*time.Second)
	return factory.EngineOptions{Transport: transportConfig, LifecycleErrors: lifecycleErrors, SnapshotCoordinator: coordinator, SessionRegistry: registry, Profiler: profiler}
}

func environmentValues() map[string]string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			values[key] = value
		}
	}
	return values
}

func roomSnapshotReplySink(send func(string, string, bool) (string, error)) snapshot.ReplySink {
	return func(request snapshot.RoomSnapshotRequest, reply string) error {
		_, err := send(request.Author, reply, request.Whisper)
		if err != nil {
			log.Printf("room snapshot reply delivery: %v", err)
		}
		return err
	}
}

func (x lifecycleEngine) Start(ctx context.Context) error { return x.e.StartContext(ctx) }
func (x lifecycleEngine) Stop(ctx context.Context) error  { return x.e.StopContext(ctx) }
func (x lifecycleEngine) Healthy() bool                   { return x.e.Healthy() }

func newAutoMoveProductionOptions(c *config.Config, master factory.EngineOptions) (*core.AutoMoveState, factory.EngineOptions, factory.EngineOptions) {
	state := core.NewAutoMoveState()
	master.AutoMoveState = state
	replicaTransport := master.Transport
	if replicaTransport.Profiler == nil {
		replicaTransport.Profiler = master.Profiler
	}
	return state, master, factory.EngineOptions{Transport: replicaTransport, LifecycleErrors: master.LifecycleErrors, AutoMoveState: state, Profiler: master.Profiler}
}

func lifecyclePolicy(c *config.Config) core.RetryPolicy {
	p := core.RetryPolicy{Interval: time.Second, StopTimeout: 10 * time.Second}
	if c == nil || !c.AutoReconnect {
		p.DisableHealthChecks = true
		p.MaxRetries = 1
		return p
	}
	if c.ConnectionHeartbitIntervalMinutes > 0 {
		p.HealthInterval = time.Duration(c.ConnectionHeartbitIntervalMinutes) * time.Minute
	}
	// Saturn's scheduler keeps recovering a disconnected host until shutdown.
	p.MaxRetries = 0
	return p
}

// newFixedEngineLifecycle preserves the original fixed-master lifecycle for
// callers that do not use the replaceable production host graph.
func newFixedEngineLifecycle(e *core.EngineImpl, c *config.Config) *core.Lifecycle {
	lifecycle := core.NewLifecycle(func() core.LifecycleEngine { return lifecycleEngine{e} }, lifecyclePolicy(c))
	go func() {
		for err := range lifecycle.Errors() {
			log.Printf("lifecycle: %v", err)
		}
	}()
	return lifecycle
}

func main() {
	flag.Parse()
	log.SetFlags(0)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c := config.SetupConfig()
	resolvedProfiling, err := c.Profiling.Resolve(config.ValueReader{Environment: environmentValues()})
	if err != nil {
		log.Fatal("Invalid profiling configuration: ", err)
	}
	performanceProfiler := profiling.New(profiling.Settings{
		Enabled:                resolvedProfiling.Enabled,
		SlowCommandThreshold:   resolvedProfiling.SlowCommandThreshold,
		SlowStageThreshold:     resolvedProfiling.SlowStageThreshold,
		SlowTransportThreshold: resolvedProfiling.SlowTransportThreshold,
	}, slog.Default())
	if resolvedProfiling.Enabled {
		slog.Info("profiling.regular_commands.enabled",
			"slow_command_ms", resolvedProfiling.SlowCommandThresholdMillis,
			"slow_stage_ms", resolvedProfiling.SlowStageThresholdMillis,
			"slow_transport_ms", resolvedProfiling.SlowTransportThresholdMillis,
			"excluded_command", "l",
		)
		profileServer, profileErr := profiling.StartServer(ctx, profiling.ServerConfig{
			Address:              resolvedProfiling.ListenAddress,
			BlockProfileRate:     resolvedProfiling.BlockProfileRate,
			MutexProfileFraction: resolvedProfiling.MutexProfileFraction,
		}, slog.Default())
		if profileErr != nil {
			log.Fatal("Can't start profiling endpoint: ", profileErr)
		}
		defer func() {
			shutdownCtx, shutdown := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdown()
			if closeErr := profileServer.Close(shutdownCtx); closeErr != nil {
				log.Printf("profiling shutdown: %v", closeErr)
			}
		}()
	}
	db, err := sqlite.Open(ctx, sqlite.Config{Path: c.DbPath})
	if err != nil {
		log.Fatal("Can't connect to db: ", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Printf("database shutdown: %v", err)
		}
	}()

	transportErrors := make(chan error, 16)
	binding := newMasterBinding(nil)
	snapshotOptions := newRoomSnapshotEngineOptions(c, transportErrors, roomSnapshotReplySink(masterReplySender(binding)), performanceProfiler)
	_, snapshotOptions, replicaOptions := newAutoMoveProductionOptions(c, snapshotOptions)
	manager := core.NewReplicaManager(c.Channel)
	directory := core.NewEngineRoomUserDirectory(nil, manager)
	rf := factory.ReplicaFactory{Config: c, Repository: db, Options: replicaOptions}
	// The room-agent runtime is process-owned. Its master-facing callbacks resolve
	// binding on each use, while each master receives a fresh listener.
	roomAgent, err := newLiveAgent(c, binding, db, directory)
	if err != nil {
		log.Fatal("Can't configure room agent: ", err)
	}

	var hostLifecycle *core.HostLifecycle
	buildMasterGraph := func(context.Context) (any, error) {
		e, err := factory.NewEngineWithOptions(model.MASTER, c, db, snapshotOptions)
		if err != nil {
			return nil, err
		}
		e.SetReplicaController(core.NewManagedReplicaController(manager, newProductionReplicaConstructor(rf)))
		e.SetSupportReplicaRelay(core.NewSupportReplicaRelay(manager, c.AdminTrips))
		e.SetHostLifecycleController(hostLifecycle)
		e.OnlineSetListener = listener.NewOnlineSetListener(e, newAutorunCallback(c))
		e.UserChatListener = listener.NewUserChatListenerWithChain(e, message.DefaultChainWithParticipation(roomAgent.Participation))
		if err := command.RegisterUserUtilitiesWithDirectAgent(core.BindCredentialedRoomSnapshotMaster(e), roomAgent.DirectSubmitter); err != nil {
			return e, err
		}
		return e, nil
	}
	supervisor := NewHostSupervisor(nil, func(stopCtx context.Context, master any) error {
		host, ok := master.(*core.EngineImpl)
		if !ok {
			return fmt.Errorf("master host has unexpected type %T", master)
		}
		return host.StopContext(stopCtx)
	}, buildMasterGraph, func(startCtx context.Context, candidate any) error {
		host, ok := candidate.(*core.EngineImpl)
		if !ok {
			return fmt.Errorf("fresh master has unexpected type %T", candidate)
		}
		return host.StartContext(startCtx)
	}, func(candidate any) {
		host, ok := candidate.(*core.EngineImpl)
		if candidate != nil && !ok {
			return
		}
		binding.Rebind(host)
		directory.RebindHost(host)
	})
	hostLifecycle = newProductionHostLifecycle(ctx, supervisor, func(result core.LifecycleResult) {
		if result.Err != nil {
			log.Printf("host lifecycle %s: %v", result.Kind, result.Err)
		}
	})
	defer hostLifecycle.Close()
	if err := supervisor.StartInitial(ctx); err != nil {
		log.Fatal(err)
	}
	go runHostRecovery(ctx, transportErrors, lifecyclePolicy(c), func() bool {
		master, ok := supervisor.Master().(*core.EngineImpl)
		return ok && master != nil && master.Healthy()
	}, func(requestCtx context.Context) error {
		if hostLifecycle.Terminal() {
			return nil
		}
		return hostLifecycle.RequestRestart(requestCtx)
	}, func(err error) {
		log.Printf("transport: %v", err)
	})
	<-ctx.Done()
	hostLifecycle.Close()
	stopCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	if err := supervisor.SignalTeardown(func(teardownCtx context.Context) error {
		roomAgent.Close()
		return errors.Join(supervisor.Shutdown(teardownCtx), manager.StopAll(teardownCtx))
	}, stopCtx); err != nil {
		log.Printf("process teardown: %v", err)
	}
}
