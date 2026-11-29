// SPDX-FileCopyrightText: 2026 Sayantan Santra <sayantan.santra689@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"
)

func waitForServer(t *testing.T, url string) {
	t.Helper()
	client := &http.Client{
		Timeout: 200 * time.Millisecond,
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			return
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatalf("server did not become ready: %s", url)
}

func newClient(t *testing.T) *http.Client {
	t.Helper()

	if err := godotenv.Load("../.env"); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{}
	client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req.Header.Set("X-API-Key", "testing")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:89.0) Gecko/20100101 Firefox/89.0")
		return http.DefaultTransport.RoundTrip(req)
	})

	return client
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func getResp(t *testing.T, client *http.Client, addr string) (int, map[string]any) {
	resp, err := client.Get(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var js map[string]any
	_ = json.Unmarshal(body, &js)
	return resp.StatusCode, js
}

func TestServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	script := `#!/bin/sh
	cd ..
	go build -o self-ip .
	export API_KEY=testing
    export SELF_IP_API_KEY=UhuczvvNFNF556G7h3dShwptYgk4sopmoQfqxuaAW50JifRbVzBQgEGqXnEIR9Q56nTNMSyTVfHy2uCNQOQdUA
	export SELF_IP_API_KEY_HASH_ALGORITHM=SHA512
    export SELF_IP_ENABLE_PORT_CHECKER=True
	export SELF_IP_ENABLE_HOSTNAME=True
    rm -f ./state/banManager.gob
	./self-ip
	`
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cancel()
		_ = cmd.Wait()
	})

	waitForServer(t, "http://127.0.0.1:1729/healthz")
	client := newClient(t)

	status, resp := getResp(t, client, "http://localhost:3213?ip=85.214.143.21&mode=short")
	assert.Equal(t, 200, status)
	assert.Equal(t, "85.214.143.21", resp["ip"])
	assert.Equal(t, "Germany", resp["country"])

	status, resp = getResp(t, client, "http://localhost:3213?ip=85.214.143.21&mode=echoip")
	assert.Equal(t, "A6724", resp["asn"])
	assert.Equal(t, "Mozilla", resp["user_agent"].(map[string]any)["product"])

	status, resp = getResp(t, client, "http://localhost:3213?ip=1.1.1.1&mode=full")
	assert.Equal(t, "AU", resp["registered_country"].(map[string]any)["iso_code"])
	assert.Equal(t, "one.one.one.one", resp["hostname"])

	status, resp = getResp(t, client, "http://localhost:3213/portcheck?ip=8.8.8.8&port=53")
	assert.Equal(t, true, resp["reachable"])
	assert.Equal(t, 53.0, resp["port"])

	for range 5 {
		status, resp = getResp(t, client, "http://localhost:3213?ip=85.214.143.21&mode=bad")
		assert.Equal(t, 400, status)
	}
	status, resp = getResp(t, client, "http://localhost:3213?ip=85.214.143.21&mode=bad")
	assert.Equal(t, 429, status)
}
