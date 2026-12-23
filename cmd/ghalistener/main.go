package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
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

	if err := runLoop(ctx, func(ctx context.Context) error {
		return run(ctx, config)
	}, sleepContext); err != nil {
		log.Printf("Application returned an error: %v", err)
		os.Exit(1)
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func runLoop(ctx context.Context, runFn func(context.Context) error, sleep func(context.Context, time.Duration) bool) error {
	invalidSessionAttempts := 0
	for {
		err := runFn(ctx)
		if err == nil {
			return nil
		}

		if wait, ok := rateLimitWait(err); ok {
			invalidSessionAttempts = 0
			// Exiting would get the pod recreated at once, and the new pod would
			// hit the same spent quota, so wait for the reset in-process.
			log.Printf("Rate limited by GitHub, restarting the listener in %s: %v", wait.Round(time.Second), err)
			if !sleep(ctx, wait) {
				return nil
			}
			continue
		}

		if wait, ok := invalidSessionWait(err, invalidSessionAttempts); ok {
			invalidSessionAttempts++
			// Exiting would get the pod recreated immediately with no backoff
			// while the broker is still returning malformed sessions, so back off
			// and retry session creation in-process.
			log.Printf("Received invalid message session from GitHub, restarting the listener in %s: %v", wait.Round(time.Second), err)
			if !sleep(ctx, wait) {
				return nil
			}
			continue
		}

		return err
	}
}

const (
	rateLimitFallbackWait = time.Minute
	rateLimitMaxWait      = time.Hour
	rateLimitMaxJitter    = 30 * time.Second

	invalidSessionInitialWait = 5 * time.Second
	invalidSessionMaxWait     = time.Minute
	invalidSessionMaxJitter   = 5 * time.Second
)

var errInvalidSession = errors.New("invalid message session")

// validateSession ensures the broker returned a usable message queue URL
// before the listener applies initial statistics or starts polling.
func validateSession(session scaleset.RunnerScaleSetSession) error {
	trimmed := strings.TrimSpace(session.MessageQueueURL)
	if trimmed == "" {
		return fmt.Errorf("%w: empty messageQueueUrl (sessionId=%s)", errInvalidSession, session.SessionID)
	}
	if trimmed != session.MessageQueueURL {
		return fmt.Errorf("%w: malformed messageQueueUrl %q (sessionId=%s)", errInvalidSession, session.MessageQueueURL, session.SessionID)
	}
	u, err := url.Parse(session.MessageQueueURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("%w: malformed messageQueueUrl %q (sessionId=%s)", errInvalidSession, session.MessageQueueURL, session.SessionID)
	}
	return nil
}

// invalidSessionWait reports how long to wait before recreating a message
// session after receiving an invalid session response, and false when err is
// not an invalid session error.
func invalidSessionWait(err error, attempt int) (time.Duration, bool) {
	if !errors.Is(err, errInvalidSession) {
		return 0, false
	}

	wait := invalidSessionInitialWait
	for range attempt {
		if wait >= invalidSessionMaxWait {
			wait = invalidSessionMaxWait
			break
		}
		wait *= 2
	}
	wait = min(wait, invalidSessionMaxWait)

	return wait + rand.N(invalidSessionMaxJitter), true
}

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

	sessionClient, err := scalesetClient.MessageSessionClient(
		ctx,
		config.RunnerScaleSetID,
		hostname,
	)
	if err != nil {
		return fmt.Errorf("failed to create actions message session client: %w", err)
	}
	defer func() {
		if err := sessionClient.Close(context.Background()); err != nil {
			logger.Error("Failed to close session client", "error", err)
		}
	}()

	if err := validateSession(sessionClient.Session()); err != nil {
		return err
	}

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
