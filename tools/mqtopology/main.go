// Command mqtopology declares or verifies the broker objects CityFlow producers
// depend on. It runs before any service in scripts/microservices/start-local.ps1
// and is idempotent, so it is safe to run on every start.
//
//	go run ./tools/mqtopology           # declare
//	go run ./tools/mqtopology -check    # verify only
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"strings"
	"time"

	"cityflow/internal/platform/mq"

	"github.com/joho/godotenv"
)

func main() {
	url := flag.String("url", "", "broker address; defaults to CITYFLOW_MQ_URL, then RABBITMQ_URL")
	check := flag.Bool("check", false, "only verify that the topology exists")
	flag.Parse()

	// Services load .env themselves; this tool runs from the repository root too.
	_ = godotenv.Load(".env")

	addr := strings.TrimSpace(*url)
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("CITYFLOW_MQ_URL"))
	}
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("RABBITMQ_URL"))
	}
	if addr == "" {
		log.Printf("mq topology: no broker configured; skipping")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	topology := mq.CityFlowTopology()
	if *check {
		if err := mq.WaitTopology(ctx, addr, topology, time.Second); err != nil {
			log.Fatalf("mq topology is not ready: %v", err)
		}
		log.Printf("mq topology is ready")
		return
	}
	if err := mq.DeclareTopology(ctx, addr, topology); err != nil {
		log.Fatalf("declare mq topology: %v", err)
	}
	log.Printf("mq topology declared")
}
