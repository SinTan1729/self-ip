// SPDX-FileCopyrightText: 2026 Sayantan Santra <sayantan.santra689@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	h "github.com/SinTan1729/self-ip/handlers"
	i "github.com/SinTan1729/self-ip/internal"
)

var Version = "unknown"

func main() {
	log.SetFlags(0)
	log.SetOutput(new(i.LogWriter))

	if Version == "unknown" {
		log.Println(i.Blue + "Self IP (dev build)" + i.Reset)
	} else {
		log.Printf(i.Blue+"Self IP v%s"+i.Reset, Version)
	}
	log.Println(i.Blue + "https://github.com/SinTan1729/self-ip" + i.Reset)
	log.Println("-----------------")

	i.GetDatabases()

	databases := &i.DatabaseStore{}
	if err := databases.Reload(); err != nil {
		log.Fatal(err)
	}
	defer databases.Close()

	apiKey, flag := os.LookupEnv("SELF_IP_API_KEY")
	if !flag {
		log.Fatal("No API key was provided.")
	}
	hashAlg, _ := os.LookupEnv("SELF_IP_API_KEY_HASH_ALGORITHM")
	switch hashAlg {
	case "SHA512":
		log.Println("Using SHA512 for API key verification.")
	case "Argon2":
		log.Println("Using Argon2 for API key verification. SHA512 is recommended.")
	default:
		log.Fatal("An algorithm needs to be provided. SHA512 is recommended.")
	}

	var trustedProxies []netip.Prefix
	go databases.ScheduleUpdates()
	if trustedProxiesEnv, flag := os.LookupEnv("SELF_IP_TRUSTED_PROXIES"); flag {
		if p, err := i.ParseTrustedProxies(trustedProxiesEnv); err == nil {
			trustedProxies = p
		} else {
			log.Fatal("Error processing trusted proxies:", err)
		}
	}
	if trustedProxies != nil {
		log.Println("Using trusted proxies:", i.PrettyPrintArray(trustedProxies))
	}

	var banManager *i.BanManager
	if b, err := i.InitBanManager(); err == nil {
		log.Println("Initiated rate limiter.")
		banManager = b
	} else {
		log.Fatal("Failed to initiate rate limiter: ", err)
	}

	appData := i.AppData{
		Databases:  databases,
		Proxies:    trustedProxies,
		BanManager: banManager,
	}
	appData.Config.ApiKeys = make(map[string]struct{})
	for key := range strings.SplitSeq(apiKey, ",") {
		appData.Config.ApiKeys[key] = struct{}{}
	}
	if hashAlg == "Argon2" && len(appData.Config.ApiKeys) > 1 {
		log.Fatal("Only one Argon2 API Key is supported at one time.")
	}
	appData.Config.ApiKeyHashAlg = hashAlg

	var listenAddr string
	listenPort := "3213"
	if a, flag := os.LookupEnv("SELF_IP_LISTEN_ADDR"); flag {
		listenAddr = a
	}
	if p, flag := os.LookupEnv("SELF_IP_LISTEN_PORT"); flag {
		listenPort = p
	}

	if e, flag := os.LookupEnv("SELF_IP_ENABLE_HOSTNAME"); flag && e == "True" {
		log.Println("Enabling hostnames in full mode.")
		appData.Config.EnableHostName = true
	} else {
		log.Println("Disabling hostnames in full mode.")
	}

	if e, flag := os.LookupEnv("SELF_IP_ENABLE_PORT_CHECKER"); flag && e == "True" {
		log.Println("Enabling port checker.")
		appData.Config.EnablePortChecker = true
		if ownIPs := i.GetOwnIPs(); ownIPs != nil {
			log.Println("Resolved own IP(s):", i.PrettyPrintArray(ownIPs))
			appData.OwnIP = ownIPs
		}
	} else {
		log.Println("Disabling port checker.")
	}

	publicMux := http.NewServeMux()
	publicMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/json", "/api":
			h.PublicHandler(w, r, &appData)
		case "/portcheck":
			h.PortHandler(w, r, &appData)
		default:
			http.Error(w, "404 Page Not Found", http.StatusNotFound)
		}
	})
	listen := fmt.Sprintf("%s:%s", listenAddr, listenPort)
	public := &http.Server{
		Addr:    listen,
		Handler: publicMux,
	}

	healthMux := http.NewServeMux()
	healthMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		h.HealthHandler(w, r, &appData)
	})
	health := &http.Server{
		Addr:    "127.0.0.1:1729",
		Handler: healthMux,
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	errc := make(chan error, 2)
	go func() {
		if err := health.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("health: %w", err)
		}
	}()
	go func() {
		if err := public.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("public: %w", err)
		}
	}()

	var reason error
	timer := time.NewTimer(100 * time.Millisecond)
	select {
	case reason = <-errc:
		timer.Stop()
	case <-sig:
		timer.Stop()
	case <-timer.C:
		log.Println("Started listening to", listen)

		select {
		case reason = <-errc:
		case <-sig:
		}
	}

	if reason != nil {
		log.Printf(i.Red+"Server failed: %v; shutting down"+i.Reset, reason)
	} else {
		log.Println("Shutting down")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := public.Shutdown(ctx); err != nil {
		log.Printf(i.Red+"Server public shutdown: %v"+i.Reset, err)
	}
	if err := health.Shutdown(ctx); err != nil {
		log.Printf(i.Red+"Server health shutdown: %v"+i.Reset, err)
	}
}
