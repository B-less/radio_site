// Command radio_site runs an internet radio directory: people sign up, add
// their stations, and anyone can listen in the browser.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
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
	mb, err := strconv.Atoi(env("MUSIC_MB", "200"))
	if err != nil {
		return fmt.Errorf("MUSIC_MB: %w", err)
	}
	app.musicLimit = int64(mb) << 20

	// Heroku only passes web traffic through, so broadcasting apps can't reach us there.
	livePort := env("LIVE_PORT", "8005")
	if os.Getenv("DYNO") != "" {
		livePort = "off"
	}
	if livePort != "off" {
		ln, err := net.Listen("tcp", ":"+livePort)
		if err != nil {
			return fmt.Errorf("live shows: %w", err)
		}
		defer ln.Close()
		app.live = LiveAddress{Host: os.Getenv("LIVE_HOST"), Port: ln.Addr().(*net.TCPAddr).Port}
		go app.serveLive(ln)
		log.Printf("live shows on %s", ln.Addr())
	}

	srv := &http.Server{
		Addr:              net.JoinHostPort(os.Getenv("HOST"), env("PORT", "8000")),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.RegisterOnShutdown(app.hub.close) // or listeners would keep us waiting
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
