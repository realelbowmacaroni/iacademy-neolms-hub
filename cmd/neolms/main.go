package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/sink"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "login":
		err = runLogin(ctx, args)
	case "sync-once":
		err = runSyncOnce(ctx, args)
	case "migrate":
		err = runMigrate(ctx, args)
	case "serve":
		err = runServe(ctx, args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", cmd)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		log.Fatalf("%s failed: %v", cmd, err)
	}
}

func runLogin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	headed := fs.Bool("headed", false, "open a visible browser window for interactive SSO login")
	fresh := fs.Bool("fresh", false, "ignore any saved session in AUTH_FILE and perform a fresh login")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateFor("login"); err != nil {
		return err
	}

	s, err := newScraper(cfg)
	if err != nil {
		return err
	}

	if err := s.Login(ctx, scraper.LoginOptions{
		Headed: *headed,
		Fresh:  *fresh,
	}); err != nil {
		return err
	}

	log.Printf("NEO LMS login ready (session stored at %s)", cfg.AuthFile)
	return nil
}

func runSyncOnce(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sync-once", flag.ExitOnError)
	courseID := fs.String("course", "", "restrict scrape to a single NEO LMS class ID")
	limit := fs.Int("limit", 0, "maximum number of lessons to scrape per course (0 = unlimited)")
	assessmentsLimit := fs.Int("assessments-limit", 0, "maximum number of assessments to scrape per course (0 = unlimited)")
	skipLessons := fs.Bool("skip-lessons", false, "skip scraping lessons and sections")
	skipAssessments := fs.Bool("skip-assessments", false, "skip scraping assignments and quizzes")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateFor("sync-once"); err != nil {
		return err
	}

	blobStore, err := repository.NewLocalBlobStore(cfg.PDFDir)
	if err != nil {
		return fmt.Errorf("init blob store: %w", err)
	}

	s, err := scraper.NewChromeScraper(cfg)
	if err != nil {
		return err
	}
	s.SetBlobStore(blobStore)

	svc, err := service.NewSyncService(s, model.NewDiffEngine())
	if err != nil {
		return fmt.Errorf("init sync service: %w", err)
	}

	var notionStore repository.NotionSyncStore
	if cfg.DatabaseURL != "" {
		repo, dbErr := repository.NewPostgresRepo(ctx, cfg.DatabaseURL)
		if dbErr != nil {
			return fmt.Errorf("connect postgres: %w", dbErr)
		}
		defer repo.Close()
		if migErr := repo.Migrate(ctx); migErr != nil {
			return fmt.Errorf("migrate postgres: %w", migErr)
		}
		svc.SetStore(repo)
		notionStore = repo
	} else {
		log.Printf("DATABASE_URL not set; running sync-once without PostgreSQL cache persistence")
	}

	syncSink, err := buildSyncSink(cfg, notionStore, blobStore)
	if err != nil {
		return fmt.Errorf("init sync sink: %w", err)
	}
	svc.SetSink(syncSink)

	res, err := svc.SyncOnce(ctx, scraper.ScrapeOptions{
		CourseID:        *courseID,
		MaxLessons:      *limit,
		MaxAssessments:  *assessmentsLimit,
		SkipLessons:     *skipLessons,
		SkipAssessments: *skipAssessments,
	})
	if err != nil {
		if res.Status == model.ScrapeRunStatusPartial {
			logSyncSummary(res, cfg.PDFDir)
		}
		return err
	}

	logSyncSummary(res, cfg.PDFDir)
	return nil
}

func logSyncSummary(res service.SyncResult, pdfDir string) {
	snap := res.Snapshot
	var storedPDFs, storedImages int
	for _, doc := range snap.Documents {
		if doc.StorageKey == "" {
			continue
		}
		switch doc.Source {
		case model.DocumentSourceFlowPaperPDF:
			storedPDFs++
		case model.DocumentSourceInlineImage:
			storedImages++
		}
	}

	rep := res.SinkReport
	log.Printf("sync-once complete (status=%s) in %s: %d courses, %d lessons, %d sections, %d documents (%d PDFs, %d images in %s), %d assessments (%d total changes) | sink=%s (courses +%d/~%d, assessments +%d/~%d, notes +%d/~%d, files uploaded=%d reused=%d fallback=%d, errors=%d)",
		res.Status,
		res.Duration.Round(100*time.Millisecond),
		len(snap.Courses), len(snap.Lessons), len(snap.Sections), len(snap.Documents),
		storedPDFs, storedImages, pdfDir, len(snap.Assessments), res.Summary.TotalChanges(),
		rep.SinkName,
		rep.CoursesCreated, rep.CoursesUpdated,
		rep.AssessmentsCreated, rep.AssessmentsUpdated,
		rep.NotesCreated, rep.NotesUpdated,
		rep.FilesUploaded, rep.FilesReused, rep.FilesFallback,
		len(rep.Errors))
}

func buildSyncSink(cfg *config.Config, syncStore repository.NotionSyncStore, blobStore repository.BlobStore) (sink.SyncSink, error) {
	if err := cfg.ValidateNotionSink(); err != nil {
		return nil, err
	}
	switch cfg.SinkType {
	case "", "none":
		return sink.NewNoopSink(), nil
	case "studyhub":
		if syncStore == nil {
			return nil, errors.New("SINK_TYPE=studyhub requires DATABASE_URL for notion_sync_map persistence")
		}
		return sink.NewStudyHubNotionSink(sink.StudyHubConfig{
			Token:              cfg.NotionToken,
			APIBaseURL:         cfg.NotionAPIBaseURL,
			LearningTopicsDBID: cfg.NotionLearningTopicsDBID,
			SchoolPlannerDBID:  cfg.NotionSchoolPlannerDBID,
			NotesDBID:          cfg.NotionNotesDBID,
			CourseTemplateID:   cfg.NotionCourseTemplateID,
			ActiveSemester:     cfg.NotionActiveSemester,
			TermMap:            cfg.NotionTermMap,
			CourseAllowlist:    cfg.NotionCourseAllowlist,
			CourseDenylist:     cfg.NotionCourseDenylist,
			MaxFileBytes:       cfg.NotionMaxFileBytes,
			FallbackBaseURL:    cfg.NotionFallbackBaseURL,
		}, syncStore, blobStore)
	default:
		return nil, fmt.Errorf("unsupported SINK_TYPE %q", cfg.SinkType)
	}
}

func runMigrate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateFor("migrate"); err != nil {
		return err
	}

	repo, err := repository.NewPostgresRepo(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer repo.Close()

	if err := repo.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate postgres: %w", err)
	}

	log.Printf("PostgreSQL migrations up to date")
	return nil
}

func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateFor("serve"); err != nil {
		return err
	}

	repo, err := repository.NewPostgresRepo(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer repo.Close()

	if err := repo.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate postgres: %w", err)
	}

	blobStore, err := repository.NewLocalBlobStore(cfg.PDFDir)
	if err != nil {
		return fmt.Errorf("init blob store: %w", err)
	}

	s, err := scraper.NewChromeScraper(cfg)
	if err != nil {
		return fmt.Errorf("init scraper: %w", err)
	}
	s.SetBlobStore(blobStore)

	syncSvc, err := service.NewSyncService(s, model.NewDiffEngine())
	if err != nil {
		return fmt.Errorf("init sync service: %w", err)
	}
	syncSvc.SetStore(repo)

	syncSink, err := buildSyncSink(cfg, repo, blobStore)
	if err != nil {
		return fmt.Errorf("init sync sink: %w", err)
	}
	syncSvc.SetSink(syncSink)

	querySvc, err := service.NewQueryService(repo, blobStore)
	if err != nil {
		return fmt.Errorf("init query service: %w", err)
	}

	scheduler, err := service.NewScheduler(syncSvc, service.SchedulerOptions{
		Interval:      cfg.SyncInterval,
		SyncOnStartup: cfg.SyncOnStartup,
		Logf:          log.Printf,
	})
	if err != nil {
		return fmt.Errorf("init scheduler: %w", err)
	}

	logger := slog.Default()
	handler, err := buildServeHandler(cfg, querySvc, syncSvc, scheduler, logger)
	if err != nil {
		return fmt.Errorf("init http handler: %w", err)
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	var wg sync.WaitGroup
	if scheduler.Enabled() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scheduler.Run(serveCtx)
		}()
	}

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	log.Printf("neolms serve listening on %s (mcp=%t, sync_interval=%s, sync_on_startup=%t, sink=%s)",
		cfg.HTTPAddr, cfg.MCPEnabled, cfg.SyncInterval, cfg.SyncOnStartup, syncSink.Name())

	var runErr error
	select {
	case serveErr := <-errCh:
		runErr = serveErr
		cancelServe()
	case <-ctx.Done():
		log.Printf("shutting down neolms serve...")
		cancelServe()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer shutdownCancel()
		if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
			runErr = fmt.Errorf("http shutdown: %w", shutdownErr)
		}
	}

	wg.Wait()
	return runErr
}

// newScraper constructs the configured Scraper backend.
func newScraper(cfg *config.Config) (scraper.Scraper, error) {
	return scraper.NewChromeScraper(cfg)
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage: neolms <command> [flags]

Commands:
  login [--headed] [--fresh]             Authenticate with NEO LMS and persist session cookies to AUTH_FILE
  sync-once [--course=<id>] [--limit=<n>] [--assessments-limit=<n>] [--skip-lessons] [--skip-assessments]
                                         Run a single read-only scrape and diff cycle
  migrate                                Apply embedded SQL migrations to DATABASE_URL
  serve                                  Start the HTTP API, MCP server, and background scheduler
`)
}
