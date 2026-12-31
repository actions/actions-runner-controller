package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/actions/actions-runner-controller/cmd/ghalistener/config"
	"github.com/actions/actions-runner-controller/cmd/ghalistener/metrics"
	"github.com/actions/actions-runner-controller/cmd/ghalistener/scaler"
	"github.com/actions/actions-runner-controller/github/actions"
	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	configPath, ok := os.LookupEnv("LISTENER_CONFIG_PATH")
	if !ok {
		fmt.Fprintf(os.Stderr, "Error: LISTENER_CONFIG_PATH environment variable is not set\n")
		os.Exit(1)
	}

	config, err := config.Read(ctx, configPath)
	if err != nil {
		log.Printf("Failed to read config: %v", err)
		os.Exit(1)
	}

	for {
		err := run(ctx, config)
		if err == nil {
			return
		}

		wait, ok := rateLimitWait(err)
		if !ok {
			log.Printf("Application returned an error: %v", err)
			os.Exit(exitCode(err))
		}

		// Exiting would get the pod recreated at once, and the new pod would
		// hit the same spent quota, so wait for the reset in-process.
		log.Printf("Rate limited by GitHub, restarting the listener in %s: %v", wait.Round(time.Second), err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

const (
	rateLimitFallbackWait = time.Minute
	rateLimitMaxWait      = time.Hour
	rateLimitMaxJitter    = 30 * time.Second
)

// rateLimitWait reports how long to wait before restarting the listener
// after err, and false when err is not a rate limit.
func rateLimitWait(err error) (time.Duration, bool) {
	var rl *scaleset.RateLimitError
	if !errors.As(err, &rl) {
		return 0, false
	}

	wait := rl.RetryAfter
	if wait <= 0 {
		wait = rateLimitFallbackWait
	}
	wait = min(wait, rateLimitMaxWait)

	// Listeners sharing an installation all see the same reset time.
	return wait + rand.N(rateLimitMaxJitter), true
}

// errRunnerScaleSetNotFound marks a failure that no restart can fix: the
// Actions service does not know the runner scale set ID this listener was
// configured with.
var errRunnerScaleSetNotFound = errors.New("runner scale set not found")

func exitCode(err error) int {
	if errors.Is(err, errRunnerScaleSetNotFound) {
		return config.ExitCodeRunnerScaleSetNotFound
	}
	return 1
}

// runnerScaleSetNotFoundException is the exception the Actions service returns
// when it does not know the scale set ID a session is requested for. The
// scaleset client has no sentinel for it, so it is matched by name, the same
// way the client classifies the exceptions it does map.
const runnerScaleSetNotFoundException = "RunnerScaleSetNotFoundException"

// sessionClientError wraps a failure to create the message session. A bare
// not-found is not enough to call the scale set gone: the client refreshes its
// admin token on the way, and a 404 from the GitHub endpoints behind that
// (installation token, registration token, runner registration) points at
// credentials, an uninstalled app or a renamed repository instead.
func sessionClientError(err error) error {
	if errors.Is(err, scaleset.NotFoundError) && strings.Contains(err.Error(), runnerScaleSetNotFoundException) {
		return fmt.Errorf("%w: failed to create actions message session client: %w", errRunnerScaleSetNotFound, err)
	}
	return fmt.Errorf("failed to create actions message session client: %w", err)
}

func createMessageSession(ctx context.Context, logger *slog.Logger, create func(context.Context) (*scaleset.MessageSessionClient, error)) (*scaleset.MessageSessionClient, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	for ctx.Err() == nil {
		session, err := create(ctx)
		if !errors.Is(err, scaleset.ConflictError) {
			return session, err
		}

		delay := 30*time.Second + rand.N(5*time.Second)
		logger.Info("Message session already exists; retrying", "delay", delay, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return nil, ctx.Err()
}

func run(ctx context.Context, config *config.Config) error {
	ghConfig, err := actions.ParseGitHubConfigFromURL(config.ConfigureURL)
	if err != nil {
		return fmt.Errorf("failed to parse GitHub config from URL: %w", err)
	}

	logger, err := config.Logger()
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}

	var metricsExporter metrics.ServerExporter
	if config.MetricsAddr != "" {
		metricsExporter = metrics.NewExporter(metrics.ExporterConfig{
			ScaleSetName:      config.EphemeralRunnerSetName,
			ScaleSetNamespace: config.EphemeralRunnerSetNamespace,
			Enterprise:        ghConfig.Enterprise,
			Organization:      ghConfig.Organization,
			Repository:        ghConfig.Repository,
			ServerAddr:        config.MetricsAddr,
			ServerEndpoint:    config.MetricsEndpoint,
			Metrics:           config.Metrics,
			Logger:            logger.With("component", "metrics exporter"),
		})
	}

	hostname, err := os.Hostname()
	if err != nil {
		hostname = uuid.NewString()
		logger.Info("Failed to get hostname, fallback to uuid", "uuid", hostname, "error", err)
	}

	scalesetClient, err := config.ActionsClient(logger)
	if err != nil {
		return fmt.Errorf("failed to create actions client: %w", err)
	}

	sessionClient, err := createMessageSession(ctx, logger, func(ctx context.Context) (*scaleset.MessageSessionClient, error) {
		return scalesetClient.MessageSessionClient(ctx, config.RunnerScaleSetID, hostname)
	})
	if err != nil {
		return sessionClientError(err)
	}
	defer func() {
		if err := sessionClient.Close(context.Background()); err != nil {
			logger.Error("Failed to close session client", "error", err)
		}
	}()

	if metricsExporter != nil {
		metricsExporter.RecordStatic(config.MinRunners, config.MaxRunners)
	}

	listener, err := listener.New(
		sessionClient,
		listener.Config{
			ScaleSetID: config.RunnerScaleSetID,
			MaxRunners: config.MaxRunners,
			Logger:     logger.With("component", "listener"),
		},
	)
	if err != nil {
		return fmt.Errorf("failed to create new listener: %w", err)
	}

	scaler, err := scaler.New(
		scaler.Config{
			EphemeralRunnerSetNamespace: config.EphemeralRunnerSetNamespace,
			EphemeralRunnerSetName:      config.EphemeralRunnerSetName,
			MaxRunners:                  config.MaxRunners,
			MinRunners:                  config.MinRunners,
			ScalerConfig:                config.ListenerConfig.GetScaler(),
		},
		sessionClient,
		metricsExporter,
		scaler.WithLogger(logger.With("component", "worker")),
	)
	if err != nil {
		return fmt.Errorf("failed to create new kubernetes worker: %w", err)
	}

	// Drain acknowledged job events before the listener exits.
	defer func() {
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelDrain()
		if err := scaler.Close(drainCtx); err != nil {
			logger.Error("Failed to drain queued job started events", "error", err)
		}
	}()

	g, ctx := errgroup.WithContext(ctx)
	metricsCtx, cancelMetrics := context.WithCancelCause(ctx)

	g.Go(func() error {
		logger.Info("Starting listener")
		listnerErr := listener.Run(ctx, scaler)
		cancelMetrics(fmt.Errorf("listener exited: %w", listnerErr))
		if ctx.Err() != nil && errors.Is(listnerErr, context.Canceled) {
			return nil
		}
		return listnerErr
	})

	if metricsExporter != nil {
		g.Go(func() error {
			logger.Info("Starting metrics server")
			return metricsExporter.ListenAndServe(metricsCtx)
		})
	}

	return g.Wait()
}
