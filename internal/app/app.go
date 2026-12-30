package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"plainmote/internal/auth"
	"plainmote/internal/blob"
	"plainmote/internal/config"
	"plainmote/internal/r2analytics"
	"plainmote/internal/store"
	"plainmote/internal/web"
)

// Version and Revision name the build. The image build sets them with
// -ldflags; a build from source leaves them as they are here.
var (
	Version  = "dev"
	Revision = "unknown"
)

// Run starts the web service from environment configuration and blocks until
// it receives SIGINT or SIGTERM.
func Run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	blobs, err := blob.NewS3(blob.S3Config{
		Endpoint:  cfg.BlobEndpoint,
		Bucket:    cfg.BlobBucket,
		AccessKey: cfg.BlobAccessKey,
		SecretKey: cfg.BlobSecretKey,
		Region:    cfg.BlobRegion,
	})
	if err != nil {
		return err
	}

	analytics, err := r2analytics.New(cfg.BlobEndpoint, cfg.BlobBucket, cfg.R2AnalyticsToken)
	if err != nil {
		return err
	}

	for _, provider := range []struct{ name, id, secret string }{
		{"GITHUB", cfg.GitHubID, cfg.GitHubSecret},
		{"GOOGLE", cfg.GoogleID, cfg.GoogleSecret},
	} {
		if (provider.id == "") != (provider.secret == "") {
			fmt.Fprintf(os.Stderr, "%s_CLIENT_ID and %s_CLIENT_SECRET are not both set: that sign-in is off\n", provider.name, provider.name)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := store.OpenWithOptions(ctx, cfg.DatabaseURL, cfg.TokenKey, blobs, store.Options{D2: cfg.D2, InlineText: cfg.InlineText})
	if err != nil {
		return err
	}
	defer db.Close()

	go prune(ctx, db, cfg.LogRetention)
	// A previous startup or migration may have permanently enabled D2.
	worker, cancelWorker := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); maintainD2(worker, db.MaintainD2) }()
	defer func() { cancelWorker(); <-stopped }()
	if cfg.AppendCompaction {
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			compact(workerCtx, db.CompactAppends)
		}()
		defer func() { cancel(); <-done }()
	}

	site := web.New(web.Config{
		PublicURL:          cfg.PublicURL,
		R2Analytics:        analytics,
		SessionTTL:         cfg.SessionTTL,
		MaxContent:         cfg.MaxContent,
		GoogleClientID:     cfg.GoogleID,
		GoogleClientSecret: cfg.GoogleSecret,
		TrustedProxies:     cfg.TrustedProxies,
		CloudflareLocation: cfg.VisitorLocation == config.LocationCloudflare,
		RegistrationMode:   cfg.RegistrationMode,
		AnonymousEnabled:   cfg.AnonymousEnabled,
		MCPCollaboration:   cfg.MCPCollaboration,
		DevLogin:           cfg.DevLogin,
		LogRetention:       cfg.LogRetention,
		Operator:           cfg.Operator,
		ContactEmail:       cfg.ContactEmail,
		SourceURL:          cfg.SourceURL,
		IndexNowKey:        cfg.IndexNowKey,
		BlobEndpoint:       cfg.BlobEndpoint,
		AdminKeys:          cfg.AdminKeys,
		AdminOrigins:       cfg.AdminOrigins,
		Version:            Version,
		Revision:           Revision,
		StartedAt:          time.Now().UTC(),
	}, db, auth.NewGitHub(cfg.GitHubID, cfg.GitHubSecret))
	go site.NotifyIndexNow(ctx)

	fmt.Fprintf(os.Stderr, "listening on %s\n", cfg.Listen)
	return serve(ctx, cfg.Listen, site.Handler())
}

const pruneInterval = time.Hour

// quickShareSweep is how soon after its end a signed-in quick share is
// deleted. Its link stops working at the end itself; this is the content.
const quickShareSweep = time.Minute

// prune runs on the server's context, so shutdown stops it. A failed pass is
// logged and not retried.
func prune(ctx context.Context, db *store.Store, retention time.Duration) {
	pass := func() {
		started := time.Now()
		result, err := db.Prune(ctx, retention, time.Now().UTC())
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "prune: %v\n", err)
			}
			return
		}
		if result.AccessLogs > 0 || result.Sessions > 0 || result.Pastes > 0 || result.Versions > 0 || result.Trashed > 0 {
			fmt.Fprintf(os.Stderr, "prune: removed %d access logs, %d expired sessions, %d anonymous pastes, %d old versions and %d trashed resources in %s\n",
				result.AccessLogs, result.Sessions, result.Pastes, result.Versions, result.Trashed, time.Since(started).Round(time.Millisecond))
		}
	}

	// A quick share is gone when its time is up, not within the hour: its
	// own sweep runs every minute and touches only what has ended.
	sweep := func() {
		removed, err := db.PruneQuickShares(ctx, time.Now().UTC())
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "prune quick shares: %v\n", err)
			}
			return
		}
		if removed > 0 {
			fmt.Fprintf(os.Stderr, "prune: removed %d ended quick shares\n", removed)
		}
	}

	pass()
	sweep()
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()
	quick := time.NewTicker(quickShareSweep)
	defer quick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		case <-quick.C:
			sweep()
		}
	}
}

func serve(ctx context.Context, address string, handler http.Handler) error {
	server := &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}
	serverErr := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case err := <-serverErr:
		return fmt.Errorf("serve HTTP: %w", err)
	}
}

type maintenanceSchedule struct {
	idle   time.Duration
	busy   time.Duration
	errMin time.Duration
	errMax time.Duration
}

// Legacy append compaction keeps its fixed 1m normal / 5m error cadence.
func compact(ctx context.Context, pass func(context.Context) (int64, error)) {
	runMaintenance(ctx, "append compaction", pass, maintenanceSchedule{
		idle: time.Minute, busy: time.Minute, errMin: 5 * time.Minute, errMax: 5 * time.Minute,
	})
}

// D2 storage maintenance drains eligible backlog rapidly (2s while making
// progress), backs off 15s->5m on transient upstream errors, and idles at 1m.
func maintainD2(ctx context.Context, pass func(context.Context) (int64, error)) {
	runMaintenance(ctx, "D2 storage", pass, maintenanceSchedule{
		idle: time.Minute, busy: 2 * time.Second, errMin: 15 * time.Second, errMax: 5 * time.Minute,
	})
}

func runMaintenance(ctx context.Context, name string, pass func(context.Context) (int64, error), sched maintenanceSchedule) {
	timer := time.NewTimer(sched.idle)
	defer timer.Stop()
	backoff := sched.errMin
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			start := time.Now()
			n, err := pass(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s failed: %v\n", name, err)
				timer.Reset(backoff)
				backoff = min(backoff*2, sched.errMax)
				continue
			}
			backoff = sched.errMin
			if n > 0 {
				fmt.Fprintf(os.Stderr, "%s: merged %d bytes in %s\n", name, n, time.Since(start).Round(time.Millisecond))
				timer.Reset(sched.busy)
				continue
			}
			timer.Reset(sched.idle)
		}
	}
}
