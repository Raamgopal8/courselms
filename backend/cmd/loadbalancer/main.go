package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type BackendNode struct {
	URL          *url.URL
	Alive        bool
	ReverseProxy *httputil.ReverseProxy
	ActiveConns  int64
	TotalReqs    int64
	mux          sync.RWMutex
}

func (b *BackendNode) SetAlive(alive bool) {
	b.mux.Lock()
	b.Alive = alive
	b.mux.Unlock()
}

func (b *BackendNode) IsAlive() bool {
	b.mux.RLock()
	alive := b.Alive
	b.mux.RUnlock()
	return alive
}

type LoadBalancer struct {
	nodes        []*BackendNode
	current      uint64
	strategy     string // "round-robin" or "least-conn"
	healthPath   string
	pollInterval time.Duration
}

func NewLoadBalancer(targetURLs []string, strategy string) *LoadBalancer {
	var nodes []*BackendNode

	for _, target := range targetURLs {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		parsedURL, err := url.Parse(target)
		if err != nil {
			log.Fatalf("[LB] Invalid target URL: %s", target)
		}

		proxy := httputil.NewSingleHostReverseProxy(parsedURL)

		node := &BackendNode{
			URL:          parsedURL,
			Alive:        true,
			ReverseProxy: proxy,
		}

		// Custom director for logging & proxy headers
		originalDirector := proxy.Director
		proxy.Director = func(req *http.Request) {
			originalDirector(req)
			req.Header.Set("X-Forwarded-Host", req.Header.Get("Host"))
			req.Header.Set("X-Load-Balancer", "Go-LBMesh-Macroservice-v1")
			req.Header.Set("X-Upstream-Target", parsedURL.String())
		}

		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("[LB Proxy Error] Upstream %s failed: %v", parsedURL.String(), err)
			node.SetAlive(false)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Upstream service node unreachable. Load balancer rerouting next request.",
				"target":  parsedURL.String(),
			})
		}

		nodes = append(nodes, node)
	}

	lb := &LoadBalancer{
		nodes:        nodes,
		strategy:     strategy,
		healthPath:   "/health",
		pollInterval: 5 * time.Second,
	}

	go lb.startHealthChecks()
	return lb
}

func (lb *LoadBalancer) getNextNode() *BackendNode {
	aliveNodes := []*BackendNode{}
	for _, n := range lb.nodes {
		if n.IsAlive() {
			aliveNodes = append(aliveNodes, n)
		}
	}

	if len(aliveNodes) == 0 {
		return nil
	}

	if lb.strategy == "least-conn" {
		var leastNode *BackendNode
		var minConns int64 = 1<<62 - 1

		for _, node := range aliveNodes {
			conns := atomic.LoadInt64(&node.ActiveConns)
			if conns < minConns {
				minConns = conns
				leastNode = node
			}
		}
		return leastNode
	}

	// Default: Round Robin
	idx := atomic.AddUint64(&lb.current, 1) % uint64(len(aliveNodes))
	return aliveNodes[idx]
}

func (lb *LoadBalancer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Built-in status dashboard
	if r.URL.Path == "/lb/status" {
		lb.serveStatus(w, r)
		return
	}

	node := lb.getNextNode()
	if node == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "All backend macroservice instances are currently unavailable.",
		})
		return
	}

	atomic.AddInt64(&node.ActiveConns, 1)
	atomic.AddInt64(&node.TotalReqs, 1)
	defer atomic.AddInt64(&node.ActiveConns, -1)

	node.ReverseProxy.ServeHTTP(w, r)
}

func (lb *LoadBalancer) serveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	type NodeInfo struct {
		Target      string `json:"target"`
		Alive       bool   `json:"alive"`
		ActiveConns int64  `json:"activeConnections"`
		TotalReqs   int64  `json:"totalRequests"`
	}

	info := make([]NodeInfo, len(lb.nodes))
	for i, n := range lb.nodes {
		info[i] = NodeInfo{
			Target:      n.URL.String(),
			Alive:       n.IsAlive(),
			ActiveConns: atomic.LoadInt64(&n.ActiveConns),
			TotalReqs:   atomic.LoadInt64(&n.TotalReqs),
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"loadBalancer": "Go-LBMesh-Macroservice-v1",
		"strategy":     lb.strategy,
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
		"instances":    info,
	})
}

func (lb *LoadBalancer) startHealthChecks() {
	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(lb.pollInterval)
	defer ticker.Stop()

	for range ticker.C {
		for _, node := range lb.nodes {
			go func(n *BackendNode) {
				checkURL := fmt.Sprintf("%s%s", n.URL.String(), lb.healthPath)
				resp, err := client.Get(checkURL)

				wasAlive := n.IsAlive()
				isAlive := err == nil && resp.StatusCode == http.StatusOK
				if resp != nil {
					_ = resp.Body.Close()
				}

				if wasAlive != isAlive {
					n.SetAlive(isAlive)
					statusStr := "UP"
					if !isAlive {
						statusStr = "DOWN"
					}
					log.Printf("[HealthCheck] Instance %s transitioned to %s", n.URL.String(), statusStr)
				}
			}(node)
		}
	}
}

func main() {
	port := os.Getenv("LB_PORT")
	if port == "" {
		port = os.Getenv("PORT")
	}
	if port == "" {
		port = "8080"
	}

	rawTargets := os.Getenv("BACKEND_TARGETS")
	if rawTargets == "" {
		// Default upstream macroservice instances
		rawTargets = "http://localhost:8081,http://localhost:8082,http://localhost:8083"
	}

	strategy := os.Getenv("LB_STRATEGY")
	if strategy == "" {
		strategy = "round-robin" // or "least-conn"
	}

	targets := strings.Split(rawTargets, ",")

	log.Println("=====================================================")
	log.Printf(" Starting Go Macroservice Load Balancer on :%s\n", port)
	log.Printf(" Routing Strategy: %s\n", strategy)
	log.Printf(" Upstream Targets: %v\n", targets)
	log.Println("=====================================================")

	lb := NewLoadBalancer(targets, strategy)

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      lb,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	go func() {
		log.Printf("[LB] Gateway active at http://0.0.0.0:%s\n", port)
		log.Printf("[LB] Status dashboard available at http://0.0.0.0:%s/lb/status\n", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[LB] Fatal error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("[LB] Shutting down load balancer...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("[LB] Stopped.")
}
