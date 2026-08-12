package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/adobe"
	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/gateway"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	"github.com/adobe2api/adobe2api-go/internal/netx"
	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/adobe2api/adobe2api-go/internal/store"
)

func main() {
	configPath := os.Getenv("ADOBE2API_CONFIG")
	if configPath == "" {
		configPath = filepath.Join("config", "config.json")
	}
	cfg, err := appconfig.Open(configPath)
	if err != nil {
		log.Fatal(err)
	}
	current := cfg.Get()
	tokens, err := store.OpenTokenPool(filepath.Join("config", "tokens.json"))
	if err != nil {
		log.Fatal(err)
	}
	profiles, err := store.OpenProfiles(filepath.Join("config", "refresh_profiles.json"))
	if err != nil {
		log.Fatal(err)
	}
	proxy := netx.ProxyFunc(func() (bool, string) {
		current := cfg.Get()
		return current.UseProxy, current.ProxyURL
	})
	refresher := store.NewRefresher(profiles, tokens, func() time.Duration { return time.Duration(cfg.Get().RefreshIntervalHours) * time.Hour }, proxy)
	refresher.Start()
	defer refresher.Close()
	registry := metrics.New()
	logs, err := store.OpenLogStore(filepath.Join("data", "request_logs.jsonl"), current.LogRetention, current.LogQueueSize, registry)
	if err != nil {
		log.Fatal(err)
	}
	defer logs.Close()
	client, err := adobe.NewClient(cfg.Get, registry)
	if err != nil {
		log.Fatal(err)
	}
	sched := scheduler.New(cfg.Get, client, tokens, registry)
	defer sched.Close()
	tasks := store.NewTasks(1000)
	app := gateway.New(cfg, tokens, profiles, refresher, logs, tasks, sched, client, registry)
	_, _, _ = gateway.PruneGenerated(cfg.Get(), false)
	maintenanceCtx, stopMaintenance := context.WithCancel(context.Background())
	defer stopMaintenance()
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-maintenanceCtx.Done():
				return
			case <-ticker.C:
				if _, _, err := gateway.PruneGenerated(cfg.Get(), false); err != nil {
					log.Printf("generated storage cleanup failed: %v", err)
				}
			}
		}
	}()
	server := &http.Server{Addr: current.ListenAddr, Handler: app.Router(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Duration(current.GenerateTimeoutSeconds+30) * time.Second, WriteTimeout: time.Duration(current.GenerateTimeoutSeconds+30) * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	go func() {
		log.Printf("adobe2api-go listening on %s", current.ListenAddr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	<-signals
	sched.SetDrain(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(current.ShutdownGraceSeconds)*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}
