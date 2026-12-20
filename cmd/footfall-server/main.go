// Command footfall-server receives, verifies and stores product telemetry.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/samgozman/footfall/internal/anonymize"
	"github.com/samgozman/footfall/internal/api"
	"github.com/samgozman/footfall/internal/attest"
	"github.com/samgozman/footfall/internal/config"
	"github.com/samgozman/footfall/internal/jobs"
	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/reporting"
	"github.com/samgozman/footfall/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := rootCmd(os.Getenv, os.Stdout).ExecuteContext(ctx); err != nil {
		slog.Error("footfall-server failed", slog.Any("error", err))
		os.Exit(1) //nolint:gocritic // exitAfterDefer: stop only releases the signal handler.
	}
}

func rootCmd(getenv func(string) string, out io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "footfall-server",
		Short:         "Self-hosted multi-app telemetry server",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          func(cmd *cobra.Command, _ []string) error { return serve(cmd.Context(), getenv) },
	}
	root.SetOut(out)
	root.AddCommand(
		&cobra.Command{
			Use:   "serve",
			Short: "Migrate, then serve the API and run maintenance jobs (default)",
			RunE:  func(cmd *cobra.Command, _ []string) error { return serve(cmd.Context(), getenv) },
		},
		&cobra.Command{
			Use:   "migrate",
			Short: "Apply database migrations and exit",
			RunE: func(cmd *cobra.Command, _ []string) error {
				return withStore(cmd.Context(), getenv, func(s *store.Store) error {
					return s.Migrate(cmd.Context(), time.Now())
				})
			},
		},
		&cobra.Command{
			Use:   "partitions",
			Short: "Create the current and next two monthly event partitions",
			RunE: func(cmd *cobra.Command, _ []string) error {
				return withStore(cmd.Context(), getenv, func(s *store.Store) error {
					return s.EnsurePartitions(cmd.Context(), time.Now(), 2)
				})
			},
		},
		jobsCmd(getenv),
		appCmd(getenv, out),
	)
	return root
}

func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func withStore(ctx context.Context, getenv func(string) string, fn func(*store.Store) error) error {
	url, err := config.LoadDatabase(getenv)
	if err != nil {
		return err
	}
	s, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(s)
}

func serve(ctx context.Context, getenv func(string) string) (err error) {
	cfg, err := config.LoadServer(getenv)
	if err != nil {
		return err
	}
	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	flush, err := reporting.Init(reporting.Options{
		DSN: cfg.SentryDSN, Environment: cfg.SentryEnvironment, Release: cfg.SentryRelease,
	})
	if err != nil {
		return fmt.Errorf("sentry: %w", err)
	}
	defer flush()
	defer func() { reporting.CaptureError(err, map[string]string{"component": "serve"}) }()

	s, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Migrate(ctx, time.Now()); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if cfg.ReaderPassword != "" {
		if err := s.EnsureReaderRole(ctx, cfg.ReaderPassword); err != nil {
			return err
		}
	}

	m := metrics.New()
	handler, err := api.NewHandler(api.Deps{
		Store: s, Verifier: attest.NewVerifier(), Metrics: m, Logger: logger, Now: time.Now,
		TrustedProxies: cfg.TrustedProxies, Limits: api.DefaultLimits,
	})
	if err != nil {
		return err
	}
	sched := &jobs.Scheduler{
		Store: s, Anonymizer: anonymize.Anonymizer{Pool: s.Pool()}, Metrics: m, Logger: logger, Now: time.Now,
		IdentityRetentionDays: cfg.IdentityRetentionDays, RawRetentionDays: cfg.RawRetentionDays,
	}

	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return listen(ctx, cfg.Listen, handler) })
	g.Go(func() error { return listen(ctx, cfg.MetricsListen, metricsMux) })
	g.Go(func() error {
		sched.Run(ctx, 5*time.Minute)
		return nil
	})
	logger.InfoContext(ctx, "serving", slog.String("listen", cfg.Listen), slog.String("metrics", cfg.MetricsListen),
		slog.Bool("sentry", cfg.SentryDSN != ""))
	return g.Wait()
}

func listen(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			return err
		}
		if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func jobsCmd(getenv func(string) string) *cobra.Command {
	return &cobra.Command{
		Use:       "jobs {hourly|daily}",
		Short:     "Run one maintenance job now, ignoring its schedule",
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"hourly", "daily"},
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadServer(getenv)
			if err != nil {
				return err
			}
			return withStore(cmd.Context(), getenv, func(s *store.Store) error {
				sched := &jobs.Scheduler{
					Store: s, Anonymizer: anonymize.Anonymizer{Pool: s.Pool()}, Metrics: metrics.New(),
					Logger: newLogger(cfg.LogLevel), Now: time.Now,
					IdentityRetentionDays: cfg.IdentityRetentionDays, RawRetentionDays: cfg.RawRetentionDays,
				}
				if args[0] == "hourly" {
					return sched.Hourly(cmd.Context())
				}
				return sched.Daily(cmd.Context())
			})
		},
	}
}

var (
	appIDPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	teamIDPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)
)

func appCmd(getenv func(string) string, out io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "app", Short: "Register and manage client apps"}
	cmd.AddCommand(appAddCmd(getenv), appListCmd(getenv, out), appSetCmd(getenv),
		appToggleCmd(getenv, "enable", true), appToggleCmd(getenv, "disable", false), appAllowCmd(getenv))
	return cmd
}

func appAddCmd(getenv func(string) string) *cobra.Command {
	var a store.App
	var noUnattested bool
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Register an app",
		RunE: func(cmd *cobra.Command, _ []string) error {
			a.Enabled, a.AllowUnattested = true, !noUnattested
			if err := validateApp(a); err != nil {
				return err
			}
			return withStore(cmd.Context(), getenv, func(s *store.Store) error { return s.CreateApp(cmd.Context(), a) })
		},
	}
	f := cmd.Flags()
	f.StringVar(&a.ID, "id", "", "app id slug, e.g. myapp")
	f.StringVar(&a.Name, "name", "", "display name")
	f.StringVar(&a.TeamID, "team", "", "Apple Team ID")
	f.StringArrayVar(&a.BundleIDs, "bundle", nil, "bundle id (repeatable)")
	f.StringArrayVar(&a.AttestEnvs, "env", nil, "allowed App Attest environment: production or development (repeatable)")
	f.StringVar(&a.MinAppVersion, "min-version", "", "oldest app version allowed to send")
	f.BoolVar(&a.StrictEvents, "strict", false, "accept only allowlisted event names")
	f.BoolVar(&noUnattested, "no-unattested", false, "refuse clients that cannot attest")
	for _, name := range []string{"id", "name", "team", "bundle"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func validateApp(a store.App) error {
	var problems []error
	if !appIDPattern.MatchString(a.ID) {
		problems = append(problems, fmt.Errorf("--id %q must match %s", a.ID, appIDPattern))
	}
	if !teamIDPattern.MatchString(a.TeamID) {
		problems = append(problems, fmt.Errorf("--team %q must be a 10-character Apple Team ID", a.TeamID))
	}
	problems = append(problems, validateEnvs(a.AttestEnvs))
	return errors.Join(problems...)
}

func validateEnvs(envs []string) error {
	var problems []error
	for _, e := range envs {
		if !slices.Contains([]string{string(attest.Production), string(attest.Development)}, e) {
			problems = append(problems, fmt.Errorf("--env %q must be production or development", e))
		}
	}
	return errors.Join(problems...)
}

func appListCmd(getenv func(string) string, out io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List registered apps",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStore(cmd.Context(), getenv, func(s *store.Store) error {
				apps, err := s.ListApps(cmd.Context())
				if err != nil {
					return err
				}
				w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(w, "ID\tNAME\tTEAM\tBUNDLES\tENVS\tUNATTESTED\tSTRICT\tENABLED\tMIN VERSION")
				for _, a := range apps {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%v\t%v\t%t\t%t\t%t\t%s\n", a.ID, a.Name, a.TeamID, a.BundleIDs,
						a.AttestEnvs, a.AllowUnattested, a.StrictEvents, a.Enabled, a.MinAppVersion)
				}
				return w.Flush()
			})
		},
	}
}

func appToggleCmd(getenv func(string) string, use string, enabled bool) *cobra.Command {
	return &cobra.Command{
		Use:   use + " APP_ID",
		Short: use + " an app (disabled apps get 410 and clients stop)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withStore(cmd.Context(), getenv, func(s *store.Store) error {
				return s.UpdateApp(cmd.Context(), args[0], store.AppSettings{Enabled: &enabled})
			})
		},
	}
}

func appSetCmd(getenv func(string) string) *cobra.Command {
	var minVersion string
	var strict, unattested bool
	var bundles, envs []string
	cmd := &cobra.Command{
		Use:   "set APP_ID",
		Short: "Change bundles, App Attest environments, min version, strict mode or the unattested fallback",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var set store.AppSettings
			f := cmd.Flags()
			if f.Changed("min-version") {
				set.MinAppVersion = &minVersion
			}
			if f.Changed("strict") {
				set.StrictEvents = &strict
			}
			if f.Changed("unattested") {
				set.AllowUnattested = &unattested
			}
			if f.Changed("bundle") {
				if slices.Contains(bundles, "") {
					return errors.New("--bundle must not be empty")
				}
				set.BundleIDs = bundles
			}
			if f.Changed("env") {
				if err := validateEnvs(envs); err != nil {
					return err
				}
				set.AttestEnvs = envs
			}
			return withStore(cmd.Context(), getenv, func(s *store.Store) error {
				return s.UpdateApp(cmd.Context(), args[0], set)
			})
		},
	}
	cmd.Flags().StringVar(&minVersion, "min-version", "", "oldest app version allowed to send (empty clears it)")
	cmd.Flags().BoolVar(&strict, "strict", false, "accept only allowlisted event names")
	cmd.Flags().BoolVar(&unattested, "unattested", true, "accept clients that cannot attest")
	cmd.Flags().StringArrayVar(&bundles, "bundle", nil, "bundle id (repeatable); replaces the app's whole list")
	cmd.Flags().StringArrayVar(&envs, "env", nil, "App Attest environment (repeatable); replaces the app's whole list")
	return cmd
}

func appAllowCmd(getenv func(string) string) *cobra.Command {
	return &cobra.Command{
		Use:   "allow-event APP_ID EVENT_NAME...",
		Short: "Add event names to an app's strict-mode allowlist",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withStore(cmd.Context(), getenv, func(s *store.Store) error {
				return s.AllowEvents(cmd.Context(), args[0], args[1:])
			})
		},
	}
}
