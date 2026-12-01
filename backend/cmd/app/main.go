package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/handler"
	"github.com/UnfriendlyMonkey/hsn/internal/api/http/resource"
	"github.com/UnfriendlyMonkey/hsn/internal/broker"
	"github.com/UnfriendlyMonkey/hsn/internal/cache"
	"github.com/UnfriendlyMonkey/hsn/internal/config"
	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
	"github.com/UnfriendlyMonkey/hsn/internal/service"
	"github.com/UnfriendlyMonkey/hsn/internal/storage/postgres"
)

func main() {
	cfg := config.Load()

	if err := broker.Initialize(cfg.AMQPURL); err != nil {
		log.Fatalf("rabbitmq: %v", err)
	}

	ctx := context.Background()
	cluster, err := postgres.NewCluster(ctx, cfg.DatabaseURLMaster, []string{
		cfg.DatabaseURLReplica1,
		cfg.DatabaseURLReplica2,
	})
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer cluster.Close()

	userRepo := postgres.NewUserRepo(cluster)
	tokenRepo := postgres.NewTokenRepo(cluster)
	loadTestRepo := postgres.NewLoadTestRepo(cluster)
	socialRepo := postgres.NewSocialRepo(cluster)
	dialogRepo := postgres.NewDialogRepo(cluster)
	feedCache, err := cache.NewFeedCache(cfg.RedisURL)
	if err != nil {
		log.Fatalf("redis configuration: %v", err)
	}
	defer feedCache.Close()
	if err := feedCache.Ping(ctx); err != nil {
		log.Printf("redis is unavailable; feed requests will retry when it recovers: %v", err)
	}

	authSvc := service.NewAuthService(userRepo, tokenRepo)
	userSvc := service.NewUserService(userRepo)
	loadTestSvc := service.NewLoadTestService(loadTestRepo)
	feedSvc := service.NewFeedService(socialRepo, feedCache)
	socialSvc := service.NewSocialService(socialRepo, feedSvc).WithDialogs(service.NewDialogService(dialogRepo))

	hub := broker.NewNotificationHub(cfg.AMQPURL)
	defer hub.Close()
	r := resource.NewRouter(userSvc, authSvc, loadTestSvc, socialSvc, tokenRepo, handler.NewFeedWebSocket(hub))

	srv := &http.Server{
		Addr:    cfg.HTTPAddr,
		Handler: r,
	}

	go func() {
		log.Printf("listening on %s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	defer cancelWorker()
	var workers sync.WaitGroup
	workers.Go(func() {
		feedSvc.RunRebuilder(workerCtx, func(err error) { log.Printf("feed cache rebuild: %v", err) })
	})
	workers.Go(func() {
		outbox.NewWorker(postgres.NewOutboxRepo(cluster), broker.NewPublisher(cfg.AMQPURL)).Run(workerCtx, func(err error) {
			log.Printf("outbox publisher: %v", err)
		})
	})
	workers.Go(func() {
		notifier := broker.NewPublisher(cfg.AMQPURL)
		broker.RunConsumer(workerCtx, cfg.AMQPURL, func(ctx context.Context, body []byte) error {
			return feedSvc.MaterializePost(ctx, body, notifier)
		}, func(err error) { log.Printf("feed consumer: %v", err) })
	})

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	hub.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
		if err := srv.Close(); err != nil {
			log.Printf("close server: %v", err)
		}
	}
	cancelWorker()
	workers.Wait()

	log.Println("server stopped")
}
