package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jgrant27/fc-compose/pkg/fccompose"
)

type guestConfig struct {
	Slot    int64
	Service string
	IP      string
	Gateway string
	Port    int
	CID     int64
}

func parseKernelCmdline(cmdline string) guestConfig {
	cfg := guestConfig{
		Slot:    1,
		Service: "microvm-kernel",
		IP:      "172.16.1.10",
		Gateway: "172.16.1.1",
		Port:    8443,
		CID:     116,
	}
	for _, tok := range strings.Fields(cmdline) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "fc.slot":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				cfg.Slot = n
			}
		case "fc.service":
			cfg.Service = v
		case "fc.ip":
			cfg.IP = v
		case "fc.gw":
			cfg.Gateway = v
		case "fc.port":
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Port = n
			}
		case "fc.cid":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				cfg.CID = n
			}
		}
	}
	return cfg
}

var siblingProbeTimeout = 2 * time.Second

func probeSiblings(slot int64) ([]string, bool) {
	client := &http.Client{Timeout: siblingProbeTimeout}
	var okList []string
	allOK := true

	httpTargets := []struct {
		name string
		url  string
	}{
		{"microvm-kernel", fmt.Sprintf("http://172.16.%d.10:8443/health", slot)},
		{"chain-node", fmt.Sprintf("http://172.16.%d.12:8545/health", slot)},
		{"api", fmt.Sprintf("http://172.16.%d.14:3937/health", slot)},
	}
	for _, t := range httpTargets {
		resp, err := client.Get(t.url)
		if err != nil {
			allOK = false
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			okList = append(okList, t.name)
		} else {
			allOK = false
		}
	}

	pgAddr := fmt.Sprintf("172.16.%d.11:55432", slot)
	conn, err := net.DialTimeout("tcp", pgAddr, siblingProbeTimeout)
	if err == nil {
		_ = conn.Close()
		okList = append(okList, "postgres")
	} else {
		allOK = false
	}
	return okList, allOK && len(okList) == 4
}

func tokenExistsOnDisk() bool {
	for _, p := range []string{"/root/.credentials", "/opt/actions-runner/.credentials", "/tmp/jitconfig"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func main() {
	if err := setupGuestOS(); err != nil {
		fmt.Fprintf(os.Stderr, "fc-guest-init setup warning: %v\n", err)
	}
	rawCmdline, _ := os.ReadFile("/proc/cmdline")
	cfg := parseKernelCmdline(string(rawCmdline))
	if err := configureGuestNetwork(cfg.IP); err != nil {
		fmt.Fprintf(os.Stderr, "fc-guest-init net warning (%s): %v\n", cfg.IP, err)
	}

	fmt.Printf("FC_GUEST_BOOT service=%s slot=%d ip=%s port=%d cid=%d\n",
		cfg.Service, cfg.Slot, cfg.IP, cfg.Port, cfg.CID)

	switch cfg.Service {
	case "postgres":
		ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.Port))
		if err != nil {
			fmt.Fprintf(os.Stderr, "postgres listen failed: %v\n", err)
			select {}
		}
		fmt.Printf("FC_SERVICE_READY service=postgres addr=0.0.0.0:%d\n", cfg.Port)
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				continue
			}
			_, _ = c.Write([]byte("POSTGRES_MICROVM_READY\n"))
			_ = c.Close()
		}

	case "migrate":
		pgAddr := fmt.Sprintf("172.16.%d.11:55432", cfg.Slot)
		for attempt := 0; attempt < 40; attempt++ {
			c, err := net.DialTimeout("tcp", pgAddr, 500*time.Millisecond)
			if err == nil {
				_ = c.Close()
				fmt.Printf("FC_MIGRATE_DONE slot=%d postgres=%s\n", cfg.Slot, pgAddr)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		select {}

	case "gh-runner":
		serveVsockJITRunner(cfg)

	default:
		mux := http.NewServeMux()
		handler := func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"service": cfg.Service,
				"slot":    cfg.Slot,
				"ip":      cfg.IP,
				"cid":     cfg.CID,
			})
		}
		mux.HandleFunc("/", handler)
		mux.HandleFunc("/health", handler)
		addr := fmt.Sprintf("0.0.0.0:%d", cfg.Port)
		fmt.Printf("FC_SERVICE_READY service=%s addr=%s\n", cfg.Service, addr)
		_ = http.ListenAndServe(addr, mux)
		select {}
	}
}

func serveVsockJITRunner(cfg guestConfig) {
	acceptFn, err := listenVsock(10443)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FC_VSOCK_ERROR: %v\n", err)
		select {}
	}
	fmt.Printf("FC_RUNNER_VSOCK_LISTENING cid=%d port=10443 ip=%s\n", cfg.CID, cfg.IP)
	for {
		rwc, aerr := acceptFn()
		if aerr != nil {
			continue
		}
		go handleVsockJITConn(cfg, rwc)
	}
}

func handleVsockJITConn(cfg guestConfig, rwc io.ReadWriteCloser) {
	defer func() { _ = rwc.Close() }()
	line, err := bufio.NewReader(rwc).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var payload fccompose.JITRunnerPayload
	if err := json.Unmarshal(line, &payload); err != nil {
		return
	}
	onDisk := tokenExistsOnDisk()
	siblings, allOK := probeSiblings(cfg.Slot)
	proof := fccompose.GuestJITExecutionProof{
		Slot:               cfg.Slot,
		JobID:              payload.JobID,
		Repo:               payload.Repo,
		RunnerName:         payload.RunnerName,
		Labels:             payload.Labels,
		GuestIP:            cfg.IP,
		GuestCID:           cfg.CID,
		VsockPort:          10443,
		Ephemeral:          payload.Ephemeral,
		TokenOnDisk:        onDisk,
		SiblingsVerified:   siblings,
		AllSiblingsHealthy: allOK,
	}
	raw, _ := json.Marshal(proof)
	_, _ = rwc.Write(append(raw, '\n'))
	fmt.Printf("FC_RUNNER_JIT_PROVED repo=%s runner=%s siblings=%d all_ok=%v token_on_disk=%v\n",
		payload.Repo, payload.RunnerName, len(siblings), allOK, onDisk)

	if os.Getenv("FC_EXEC_ACTIONS_RUNNER") == "1" {
		if _, err := os.Stat("/opt/actions-runner/run.sh"); err == nil && payload.EncodedJITConfig != "" {
			cmd := exec.Command("/opt/actions-runner/run.sh", "--jitconfig", payload.EncodedJITConfig)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			_ = cmd.Run()
		}
	}
}
