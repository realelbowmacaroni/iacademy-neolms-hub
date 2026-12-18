package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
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
	} else {
		log.Printf("DATABASE_URL not set; running sync-once without PostgreSQL cache persistence")
	}

	res, err := svc.SyncOnce(ctx, scraper.ScrapeOptions{
		CourseID:        *courseID,
		MaxLessons:      *limit,
		MaxAssessments:  *assessmentsLimit,
		SkipLessons:     *skipLessons,
		SkipAssessments: *skipAssessments,
	})
	if err != nil {
		return err
	}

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

	log.Printf("sync-once complete in %s: %d courses, %d lessons, %d sections, %d documents (%d PDFs, %d images in %s), %d assessments (%d total changes)",
		res.Duration.Round(100*time.Millisecond),
		len(snap.Courses), len(snap.Lessons), len(snap.Sections), len(snap.Documents),
		storedPDFs, storedImages, cfg.PDFDir, len(snap.Assessments), res.Summary.TotalChanges())
	return nil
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

	log.Printf("serve configured on %s (transport & scheduler wiring pending)", cfg.HTTPAddr)
	return errors.New("serve transport not yet wired")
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
