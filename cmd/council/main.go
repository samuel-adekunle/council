package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"github.com/samuel-adekunle/council/internal/engine"
	"github.com/samuel-adekunle/council/internal/providers"
	"github.com/samuel-adekunle/council/internal/server"
	"github.com/samuel-adekunle/council/internal/store"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8789", "HTTP listen address")
	dbPath := flag.String("db", store.DefaultDBPath(), "SQLite database path")
	flag.Parse()

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if err := st.MarkInterruptedAsPaused(); err != nil {
		log.Fatalf("mark interrupted debates: %v", err)
	}

	loader := catalog.NewDefaultLoader()
	router := providers.NewRouter(loader)
	mgr := engine.NewManager(st, loader, router)
	srvHandler := server.New(mgr)

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("council listening on http://%s (db: %s)", *addr, *dbPath)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-stop
	log.Println("shutting down council...")
	mgr.CancelAll()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	mgr.Wait()
}
