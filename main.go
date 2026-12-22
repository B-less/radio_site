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
		if len(os.Args) == 3 && os.Args[1] == "make-admin" {
			if err := store.makeAdmin(context.Background(), os.Args[2]); err != nil {
				return fmt.Errorf("make %q an admin: %w", os.Args[2], err)
			}
			fmt.Printf("%s is now an admin.\n", os.Args[2])
			return nil
		}
		return errors.New("usage: radio_site [make-admin USERNAME]")
	}

	app, err := newApp(store, env("SITE_NAME", "My Radio Site"))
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
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("listening on %s", srv.Addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
