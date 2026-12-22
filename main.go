// Command radio_site runs an internet radio directory: people sign up, add
// their stations, and anyone can listen in the browser.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" && os.Getenv("DYNO") != "" {
		// Heroku wipes its disk on every restart, so SQLite would lose everything.
		return errors.New("DATABASE_URL is not set: add a Postgres database to this Heroku app")
	}
	store, err := openStore(dbURL, env("DB_PATH", "data/radio.db"))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer store.db.Close()

	if len(os.Args) > 1 {
		return command(store, os.Args[1:])
	}

	app, err := newApp(store, newStreamChecker(os.Getenv("ALLOW_PRIVATE_STREAMS") == "1"), env("SITE_NAME", "My Radio Site"))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              ":" + env("PORT", "8000"),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		app.watchStreams(ctx)
	}()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("listening on %s", srv.Addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := srv.Shutdown(shutdown)
		<-watching
		app.jobs.Wait()
		return err
	}
}

func command(store *Store, args []string) error {
	ctx := context.Background()
	switch {
	case args[0] == "make-admin" && len(args) == 2:
		if err := store.makeAdmin(ctx, args[1]); err != nil {
			return fmt.Errorf("make %q an admin: %w", args[1], err)
		}
		fmt.Printf("%s is now an admin.\n", args[1])
		return nil
	case args[0] == "import-django" && len(args) == 4:
		report, err := store.importDjango(ctx, args[1], args[2], args[3])
		if err != nil {
			return fmt.Errorf("import: %w", err)
		}
		for _, line := range report {
			fmt.Println(line)
		}
		return nil
	}
	return errors.New("usage: radio_site [make-admin USERNAME | import-django OLD_DATABASE MEDIA_FOLDER OWNER]")
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
