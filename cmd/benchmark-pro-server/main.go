package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"

	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/ghclient"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		log.Fatalf("%s must be a number, got %q", key, v)
	}
	return f
}

func main() {
	secret := os.Getenv("WEBHOOK_SECRET")
	token := os.Getenv("GITHUB_TOKEN")
	port := env("PORT", "8080")

	if secret == "" {
		log.Fatal("WEBHOOK_SECRET is required (the secret configured on the GitHub webhook)")
	}
	if token == "" {
		log.Fatal("GITHUB_TOKEN is required (a token with repo:status and public_repo/repo scope)")
	}

	srv := NewServer(secret, ghclient.New(token))
	srv.Compare.ThresholdPct = envFloat("THRESHOLD_PCT", srv.Compare.ThresholdPct)
	srv.Compare.MinDeltaUS = envFloat("MIN_DELTA_US", srv.Compare.MinDeltaUS)
	if v := os.Getenv("STAT"); v != "" {
		if v != string(compare.StatMin) && v != string(compare.StatMedian) {
			log.Fatalf("STAT must be min or median, got %q", v)
		}
		srv.Compare.Stat = compare.Stat(v)
	}
	if wd := os.Getenv("WORKDIR"); wd != "" {
		srv.WorkDir = wd
	}

	http.Handle("/webhook", srv.Handler())
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := fmt.Fprintln(w, "ok"); err != nil {
			log.Printf("healthz: writing response: %v", err)
		}
	})

	addr := ":" + port
	log.Printf("benchmark-pro-server listening on %s (POST /webhook)", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
