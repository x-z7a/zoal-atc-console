package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/x-z7a/zoal-atc-console/internal/airline"
	"github.com/x-z7a/zoal-atc-console/internal/atc/contract"
	"github.com/x-z7a/zoal-atc-console/internal/event"
	"github.com/x-z7a/zoal-atc-console/internal/flight"
	"github.com/x-z7a/zoal-atc-console/internal/logging"
	"github.com/x-z7a/zoal-atc-console/internal/pipeline"
	"github.com/x-z7a/zoal-atc-console/internal/redis"
	"github.com/x-z7a/zoal-atc-console/internal/timetable"
	"github.com/x-z7a/zoal-atc-console/internal/transmission"
	"github.com/x-z7a/zoal-atc-console/internal/web"
)

type console struct {
	cfg     config
	log     *slog.Logger
	redis   *redis.Client
	streams *redis.Streams
	// web is what the console serves over HTTP, filled in as each
	// component starts and served once every one has.
	web     web.Router
	workers *supervisor
}

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "console: %v\n", err)
		os.Exit(2)
	}

	sink, err := logging.Open(logging.Config{
		Path: cfg.LogFile, MaxBytes: int64(cfg.LogMaxMB) << 20, MaxBackups: cfg.LogBackups,
	})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "console: configure logging: %v\n", err)
		os.Exit(1)
	}
	log := sink.Logger.With("instance", cfg.Instance)
	slog.SetDefault(log)

	exitCode := 0
	if err := run(cfg, log); err != nil {
		log.Error("console stopped with an error", "error", err)
		exitCode = 1
	} else {
		log.Info("console stopped")
	}
	if err := sink.Close(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "console: close log file: %v\n", err)
		exitCode = 1
	}
	os.Exit(exitCode)
}

// run composes the console in the order a pilot's words travel — in at the
// socket, projected, assigned to a controller, decided, and spoken back — and
// serves until it is told to stop or the listener fails.
func run(cfg config, log *slog.Logger) error {

	log.Info(
		"console starting",
		"config_file", cfg.File,
		"listen_addr", cfg.Addr,
		"redis_addr", cfg.RedisAddr,
		"redis_prefix", cfg.RedisPrefix,
		"log_file", cfg.LogFile,
		"log_max_mb", cfg.LogMaxMB,
		"log_backups", cfg.LogBackups,
		"llm_provider", cfg.LLMProvider,
		"llm_url", cfg.LLMURL,
		"llm_model", cfg.LLMModel,
		"llm_timeout", cfg.JudgeTimeout(),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, err := openRedis(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer client.Close()

	c := &console{
		cfg: cfg, log: log, redis: client, streams: redis.NewStreams(client),
		// A worker that trips on shared state is restarted rather than allowed
		// to take the console down. The sockets the gateway holds are the one
		// thing here that cannot be recovered by starting again somewhere else.
		workers: newSupervisor(log),
	}
	// A rollout builds the dataset once, before it starts a replica, because a
	// full build outlasts the health check a replacement is given. A replica
	// started afterwards finds the dataset built and opens it in seconds.
	if cfg.BuildNavdata {
		_, err := c.openDataset(ctx)
		return err
	}
	// Who on a channel has still to hear what an AI aircraft was told or
	// said, which it waits for before acting on it (#1135).
	hearings := redis.NewHearingStore(c.redis)

	// The slow parts of starting are independent of each other: building or
	// opening the navdata dataset, warming the model in Ollama and reading the
	// timetable. They run side by side, and every failure among them is
	// reported at once rather than the first one only. Nothing is started
	// until all three have succeeded, because everything after reads them.
	var (
		data                                  published
		language                              contract.LanguageModel
		day                                   *timetable.Timetable
		errDataset, errLanguage, errTimetable error
		opening                               sync.WaitGroup
	)
	opening.Go(func() { data, errDataset = c.openDataset(ctx) })
	opening.Go(func() { language, errLanguage = c.languageModel(ctx) })
	// The real day's traffic, flown near the real pilots by the spawner.
	opening.Go(func() { day, errTimetable = c.openTimetable() })
	opening.Wait()
	if day != nil {
		defer day.Close()
	}
	if err := errors.Join(errDataset, errLanguage, errTimetable); err != nil {
		log.Error("console cannot start", "error", err)
		return err
	}

	// The rest is constructors and consumer groups, milliseconds each, and
	// each step reads what the one before it built; it stays in order and
	// stops at the first failure, so no worker starts on a zero value.
	ground, err := c.startTerrain(ctx, data)
	if err != nil {
		return err
	}
	deps, err := c.controllerDependencies(data, language, ground, cfg)
	if err != nil {
		return err
	}
	flights, ownership, err := c.flights()
	if err != nil {
		return err
	}
	air, err := c.startGateway(ctx, ownership)
	if err != nil {
		return err
	}
	if err := c.startTranscriptionContext(ctx, data, flights); err != nil {
		return err
	}
	if err := c.startModelWarmer(ctx, flights); err != nil {
		return err
	}
	if err := c.startWeatherService(ctx); err != nil {
		return err
	}
	if err := c.startRecording(ctx); err != nil {
		return err
	}
	if err := c.startPanelService(ctx, flights); err != nil {
		return err
	}
	if err := c.startTraffic(ctx, data, flights); err != nil {
		return err
	}
	// Pilots hear the other aircraft's calls on their channel. An AI pilot's
	// is said by its cockpit before it is made, through this relay.
	calls, err := transmission.NewCalls(flights, c.streams, transmission.CallsConfig{
		Consumer: c.cfg.Instance, CockpitAnnounces: true,
		Settings: deps.Settings, Places: facilityPlaces(data.dataset), Telephony: airline.Designators(),
		Hearings: hearings,
	}, c.log)
	if err != nil {
		return err
	}
	if err := c.startFleet(ctx, data, ownership, flights, day, calls, hearings, deps.Field); err != nil {
		return err
	}

	// Everything a pilot's turn crosses between the transcript and the reply,
	// started the way the replay starts it too.
	var airports flight.Airports
	if data.dataset != nil {
		airports = data.dataset
	}
	work, err := pipeline.Start(pipeline.Config{
		Shared: c.redis, Streams: c.streams, Directory: data.directory, Flights: flights,
		Airports: airports, Dependencies: deps, Positional: contract.Roles,
		Consumer: c.cfg.Instance, ConsumerPerRole: true,
		Radio: transmission.WorkerConfig{
			Arbiter:   redis.NewAirtimeStore(c.redis, 0),
			Occupancy: redis.NewOccupancyStore(c.redis),
			// How long each transmission waited for its channel, which
			// staffing splits a position on (#1103).
			Waits:    redis.NewOccupancyStore(c.redis),
			Hearings: hearings,
			Voices:   redis.NewVoiceStore(c.redis), Places: facilityPlaces(data.dataset),
			Hosts: data.directory.Host,
		},
		Run: func(name string, component func(context.Context) error) {
			go c.workers.run(ctx, name, component)
		},
	}, c.log)
	if err != nil {
		return err
	}
	c.log.Info("facility started",
		"airports_with_controllers", data.dataset.Manifest().Counts["controlled"])

	go c.workers.run(ctx, "pilot calls", calls.Run)
	// A Redis inside this process has never had another console to forget.
	if !c.redis.InMemory() {
		go c.workers.run(ctx, "consumer pruning", func(ctx context.Context) error {
			return event.Prune(ctx, c.streams, event.PruneConfig{}, c.log)
		})
	}

	if err := c.serveDashboard(data, flights, work.Pictures, work.Host); err != nil {
		return err
	}
	c.serveOperator(air, work.Host)
	return c.listen(ctx, stop, air, work.Host)
}
