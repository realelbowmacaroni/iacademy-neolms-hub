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

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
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

	s, err := newScraper(cfg)
	if err != nil {
		return err
	}

	snap, err := s.ScrapeAll(ctx)
	if err != nil {
		return err
	}

	log.Printf("sync-once complete: %d courses, %d lessons, %d sections, %d documents, %d assessments",
		len(snap.Courses), len(snap.Lessons), len(snap.Sections), len(snap.Documents), len(snap.Assessments))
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
  login [--headed] [--fresh]  Authenticate with NEO LMS and persist session cookies to AUTH_FILE
  sync-once                   Run a single read-only scrape and sync cycle
  serve                       Start the HTTP API, MCP server, and background scheduler
`)
}
