package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags)
	if err := run(); err != nil {
		log.Fatalf("catalog: %v", err)
	}
}

func run() error {
	addr := flag.String("addr", envOr("CATALOG_ADDR", "127.0.0.1:18090"), "listen address (loopback only)")
	csvPath := flag.String("csv", envOr("CATALOG_CSV", defaultCSV()), "path to the CP1251 catalog CSV")
	dictPath := flag.String("dict", envOr("CATALOG_DICT", defaultDict()), "path to colloquial dictionary JSON")
	flag.Parse()

	if err := requireLoopback(*addr); err != nil {
		return err
	}

	dict, err := LoadDictionary(*dictPath)
	if err != nil {
		return err
	}
	log.Printf("dictionary: %d part terms, %d brand terms, %d model terms",
		len(dict.Parts), len(dict.Brands), len(dict.Models))

	store, err := LoadCSV(*csvPath)
	if err != nil {
		return err
	}
	store.Dict = dict
	store.Stats.DictPath = *dictPath

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	log.Printf("catalog: %d rows, %d part names, %d brands, %d models, %d with free stock; loaded in %d ms; heap %.0f MB",
		store.Stats.Rows, store.Stats.Parts, store.Stats.Brands, store.Stats.Models,
		store.Stats.WithFree, store.Stats.LoadMillis, float64(mem.HeapAlloc)/(1<<20))

	srv := &http.Server{
		Addr:              *addr,
		Handler:           NewServer(store).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("listening on http://%s (read-only, loopback only)", *addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Printf("stopping")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}

func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad listen address %q: %w", addr, err)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return nil
	}
	return fmt.Errorf("refusing to bind %q: the catalog has no auth and must stay on loopback "+
		"(127.0.0.1, ::1 or localhost)", addr)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func defaultCSV() string {
	for _, p := range []string{
		"../catalog_14-12-26_12-19.csv",
		"catalog_14-12-26_12-19.csv",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "../catalog_14-12-26_12-19.csv"
}

func defaultDict() string {
	for _, p := range []string{
		"data/colloquial.json",
		"../catalog/data/colloquial.json",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "data/colloquial.json"
}
