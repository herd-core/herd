package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/herd-core/herd/internal/config"
	"github.com/spf13/cobra"
)

var (
	deployImage   string
	deployTimeout int
	absoluteDeployTimeout int
	deployCommand         []string
	deployEnv             []string
	deployPublish         []string
	// deployWait bounds how long the CLI waits for a microVM slot when the daemon is at capacity.
	// 0 fails fast, a negative value waits forever (the historical behaviour).
	deployWait time.Duration
)

// exitCapacityExceeded is the typed failure for "the daemon is at max_global_vms" (EX_TEMPFAIL).
const exitCapacityExceeded = 75

func failCapacityExceeded(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "CAPACITY_EXCEEDED: "+format+"\n", args...)
	os.Exit(exitCapacityExceeded)
}

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy a new MicroVM session",
	Run: func(cmd *cobra.Command, args []string) {
		// Parse config to find control_bind
		cfg, err := config.Load(configPath)
		if err != nil {
			log.Fatalf("failed to load config %q: %v", configPath, err)
		}
		
		req := map[string]any{
			"image":                deployImage,
			"idle_timeout_seconds": deployTimeout,
			"ttl_seconds": absoluteDeployTimeout,
		}
		if len(deployCommand) > 0 {
			req["command"] = deployCommand
		}
		if len(deployEnv) > 0 {
			envMap := make(map[string]string, len(deployEnv))
			for _, e := range deployEnv {
				k, v, ok := strings.Cut(e, "=")
				if !ok {
					log.Fatalf("invalid env format %q: expected KEY=VALUE", e)
				}
				envMap[k] = v
			}
			req["env"] = envMap
		}

		if len(deployPublish) > 0 {
			mappings := make([]map[string]any, 0, len(deployPublish))
			for _, p := range deployPublish {
				protocol := "tcp"
				addrPart := p
				if protoParts := strings.Split(p, "/"); len(protoParts) == 2 {
					addrPart = protoParts[0]
					protocol = strings.ToLower(protoParts[1])
				}

				m := map[string]any{
					"protocol": protocol,
				}
				parts := strings.Split(addrPart, ":")

				if len(parts) == 2 {
					// host_port:guest_port OR :guest_port
					if parts[0] == "" {
						// :80
						m["host_port"] = 0
						m["host_interface"] = "0.0.0.0"
					} else {
						// 8080:80
						hPort, err := strconv.Atoi(parts[0])
						if err != nil {
							log.Fatalf("invalid host port %q in publish flag %q: %v", parts[0], p, err)
						}
						m["host_port"] = hPort
						m["host_interface"] = "0.0.0.0"
					}
					gPort, err := strconv.Atoi(parts[1])
					if err != nil {
						log.Fatalf("invalid guest port %q in publish flag %q: %v", parts[1], p, err)
					}
					m["guest_port"] = gPort
				} else if len(parts) == 3 {
					// interface:host_port:guest_port
					m["host_interface"] = parts[0]
					hPort, err := strconv.Atoi(parts[1])
					if err != nil {
						log.Fatalf("invalid host port %q in publish flag %q: %v", parts[1], p, err)
					}
					gPort, err := strconv.Atoi(parts[2])
					if err != nil {
						log.Fatalf("invalid guest port %q in publish flag %q: %v", parts[2], p, err)
					}
					m["host_port"] = hPort
					m["guest_port"] = gPort
				} else {
					log.Fatalf("invalid publish format %q: expected [[interface:]host_port]:guest_port[/protocol]", p)
				}
				mappings = append(mappings, m)
			}
			req["port_mappings"] = mappings
		}

		reqBody, _ := json.Marshal(req)

		url := fmt.Sprintf("http://%s/v1/sessions", cfg.Network.ControlBind)
		if deployWait == 0 {
			// Fail fast means: do not even queue behind the daemon's capacity semaphore.
			full, cerr := daemonAtCapacity(cfg.Network.ControlBind)
			if cerr == nil && full {
				failCapacityExceeded("daemon at max_global_vms (--wait=0, no request queued)")
			}
		}
		ctx := cmd.Context()
		if deployWait > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, deployWait)
			defer cancel()
		} else if deployWait == 0 {
			// Fail fast was decided by the capacity pre-check above; still bound the spawn itself
			// (a first image unpack can take ~30 s).
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBody))
		if err != nil {
			log.Fatalf("failed to build deploy request: %v", err)
		}
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				failCapacityExceeded("no microVM slot within --wait=%s (daemon at capacity or unreachable)", deployWait)
			}
			log.Fatalf("failed to deploy: %v", err)
		}
		defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to close response body: %v\n", cerr)
		}
	}()

		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			var rejection struct {
				Error string `json:"error"`
			}
			if resp.StatusCode == http.StatusTooManyRequests || (json.Unmarshal(body, &rejection) == nil && rejection.Error == "capacity_exceeded") {
				failCapacityExceeded("daemon at max_global_vms (status %v): %s", resp.Status, strings.TrimSpace(string(body)))
			}
			log.Fatalf("daemon rejected request (status %v): %s", resp.Status, body)
		}

		var result map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			log.Fatalf("failed to decode response: %v", err)
		}
		fmt.Printf("Successfully deployed MicroVM!\n")
		fmt.Printf("Session ID: %v\n", result["session_id"])
		fmt.Printf("Internal IP: %v\n", result["internal_ip"])
		fmt.Printf("Proxy URL: %v\n", result["proxy_address"])
		// Print port mappings so the user knows what was assigned (especially for random `:port` allocation)
		if mappings, ok := result["port_mappings"]; ok && mappings != nil {
			if ms, ok := mappings.([]any); ok && len(ms) > 0 {
				fmt.Println("Port Mappings:")
				for _, m := range ms {
					if mm, ok := m.(map[string]any); ok {
						protocol := mm["protocol"]
						hostPort := mm["host_port"]
						guestPort := mm["guest_port"]
						if mm["host_interface"] != nil && mm["host_interface"] != "0.0.0.0" {
							fmt.Printf("  %v:%v -> VM:%v/%v\n", mm["host_interface"], hostPort, guestPort, protocol)
						} else {
							fmt.Printf("  0.0.0.0:%v -> VM:%v/%v\n", hostPort, guestPort, protocol)
						}
					}
				}
			}
		}
	},
}

// daemonAtCapacity reads GET /v1/capacity; an error means the daemon predates the endpoint.
func daemonAtCapacity(controlBind string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+controlBind+"/v1/capacity", nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("capacity endpoint status %d", resp.StatusCode)
	}
	var c struct {
		Active   int `json:"active_sessions"`
		Inflight int `json:"inflight_acquires"`
		Max      int `json:"max_global_vms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return false, err
	}
	return c.Active+c.Inflight >= c.Max, nil
}

func init() {
	rootCmd.AddCommand(deployCmd)
	deployCmd.Flags().StringVar(&deployImage, "image", "docker.io/library/alpine:latest", "Image to deploy")
	deployCmd.Flags().StringSliceVar(&deployCommand, "cmd", nil, "Command to run inside the VM (e.g. --cmd=/bin/sh,-c,\"echo hello\")")
	deployCmd.Flags().StringArrayVarP(&deployEnv, "env", "e", nil, "Set environment variables (e.g. -e POSTGRES_PASSWORD=secret)")
	deployCmd.Flags().IntVar(&deployTimeout, "timeout", 0, "Idle timeout in seconds")
	deployCmd.Flags().IntVar(&absoluteDeployTimeout, "absolute-timeout", 0, "Absolute timeout in seconds")
	deployCmd.Flags().StringSliceVarP(&deployPublish, "publish", "p", nil, "Publish a port (e.g. 8080:80, :80, 1.2.3.4:8080:80)")
	deployCmd.Flags().DurationVar(&deployWait, "wait", 30*time.Second, "How long to wait for a free microVM slot before failing with exit 75 (0 = fail fast via GET /v1/capacity, negative = wait forever)")
}
