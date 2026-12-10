package main

import (
	"context"
	"log"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/smart-parking/parking-backend/internal/config"
	httpdelivery "github.com/smart-parking/parking-backend/internal/delivery/http"
	"github.com/smart-parking/parking-backend/internal/pkg/ledscreen"
	"github.com/smart-parking/parking-backend/internal/repository"
	"github.com/smart-parking/parking-backend/internal/service"
)

func main() {
	log.Println("==================================================")
	log.Println("     Starting Smart Parking Commercial Backend    ")
	log.Println("==================================================")

	// 1. Config
	cfg := config.LoadConfig()
	log.Printf("[Config] Running on port: %s, DB driver: %s\n", cfg.Port, cfg.DBDriver)

	// 2. Database
	db, err := repository.InitDatabase(cfg)
	if err != nil {
		log.Fatalf("[Database] Connection failed: %v", err)
	}
	log.Println("[Database] Connected and schema migrated successfully.")

	// 3. Repositories
	repos := repository.NewRepositoryContainer(db)

	// 4. Services
	wsHub := service.NewWebSocketHub()
	agentHub := service.NewAgentHub(repos.Agent)
	barrierSvc := service.NewBarrierService(repos.Barrier, wsHub, agentHub)
	tariffSvc := service.NewTariffService(repos.Tariff)
	displaySvc := service.NewDisplayService(wsHub, ledscreen.NewDriver)
	displaySvc.SetPaymentTimeout(time.Duration(cfg.DisplayPaymentSeconds) * time.Second)
	sessionSvc := service.NewSessionService(repos, tariffSvc, barrierSvc, wsHub, displaySvc)
	paymentSvc := service.NewPaymentService(repos, barrierSvc, displaySvc, wsHub)
	qrSvc := service.NewQRPaymentService(cfg, repos, paymentSvc, displaySvc)
	clickSvc := service.NewClickService(cfg, repos, qrSvc)
	anprSvc := service.NewANPRService(cfg, repos, tariffSvc, barrierSvc, qrSvc, displaySvc, wsHub)
	// Camera captures for the admin's debugging page, kept
	// CAPTURE_RETENTION_DAYS (cleaned up hourly).
	captureSvc := service.NewCaptureService(cfg, repos)
	anprSvc.SetCaptureService(captureSvc)
	go captureSvc.RunCleanup(context.Background(), time.Hour)
	// A manual open of an exit barrier lets the car in front through: the
	// exit lane queue moves on.
	barrierSvc.SetOperatorOpenListener(anprSvc.BarrierOpenedByOperator)
	reportSvc := service.NewReportService(repos)

	// Background watcher for Munis QR payments and payment request expiry
	go qrSvc.Run(context.Background())

	// Sessions whose exit was never recorded are cancelled after
	// STALE_SESSION_HOURS (checked every 5 min; the exit and entry apply the
	// same age themselves, so the sweep keeps the occupancy right).
	go sessionSvc.RunStaleSweep(context.Background(), time.Duration(cfg.StaleSessionHours)*time.Hour, 5*time.Minute)

	// Camera / barrier online-offline checks
	deviceMon := service.NewDeviceMonitor(repos.Camera, repos.Barrier, agentHub,
		time.Duration(cfg.DeviceCheckSeconds)*time.Second)
	go deviceMon.Run(context.Background())

	services := &httpdelivery.Services{
		Hub:       wsHub,
		Barrier:   barrierSvc,
		Tariff:    tariffSvc,
		ANPR:      anprSvc,
		Session:   sessionSvc,
		Payment:   paymentSvc,
		Report:    reportSvc,
		Display:   displaySvc,
		QRPayment: qrSvc,
		Click:     clickSvc,
		Capture:   captureSvc,
		Agents:    agentHub,
		Devices:   deviceMon,
		LiveView:  service.NewLiveView(repos.Camera, repos.Barrier, agentHub),
	}

	// 5. Fiber App & Routes
	app := fiber.New(fiber.Config{
		AppName: "Smart Parking System API v1.0",
	})

	httpdelivery.SetupRoutes(app, cfg, repos, services)

	// 6. Start Server
	log.Printf("[Server] Smart Parking Backend listening on :%s\n", cfg.Port)
	if err := app.Listen(":" + cfg.Port); err != nil {
		log.Fatalf("[Server] Failed to run: %v", err)
	}
}
