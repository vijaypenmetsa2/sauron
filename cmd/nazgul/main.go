// Nazgul: a tiny monitoring agent that reports to Sauron.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/kardianos/service"

	"mordor/internal/model"
)

const version = model.Version

type options struct {
	port     int
	token    string
	interval time.Duration
	bind     string
}

type program struct {
	opts options
	srv  *http.Server
	col  *collector
}

func (p *program) Start(s service.Service) error {
	go p.run()
	return nil
}

func (p *program) run() {
	p.col = newCollector(p.opts.interval)
	go p.col.loop()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"name":"nazgul","version":%q}`, version)
	})
	mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, r *http.Request) {
		if p.opts.token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(p.opts.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		// Sauron tells us how often it polls so we sample at the same rate.
		if ms, err := strconv.Atoi(r.URL.Query().Get("interval")); err == nil && ms > 0 {
			p.col.setInterval(time.Duration(ms) * time.Millisecond)
		}
		snap := p.col.snapshot()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(snap)
	})

	addr := fmt.Sprintf("%s:%d", p.opts.bind, p.opts.port)
	p.srv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("nazgul %s listening on %s", version, addr)
	if err := p.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("http server: %v", err)
		os.Exit(1)
	}
}

func (p *program) Stop(s service.Service) error {
	if p.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p.srv.Shutdown(ctx)
	}
	return nil
}

func usage() {
	fmt.Fprintf(os.Stderr, `nazgul %s - monitoring agent for Sauron

Usage:
  nazgul run       [--port 9877] [--token T] [--interval 2s] [--bind 0.0.0.0]
                  (interval follows Sauron's refresh rate, 0.5s-5s)
  nazgul install   [same flags]   install as a boot-time service
  nazgul uninstall                remove the service
  nazgul start | stop | restart | status
  nazgul version
`, version)
}

func main() {
	// Keep the footprint small: soft memory cap and aggressive GC.
	debug.SetMemoryLimit(40 << 20)
	debug.SetGCPercent(50)

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]

	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var o options
	fs.IntVar(&o.port, "port", 9877, "listen port")
	fs.StringVar(&o.token, "token", "", "shared secret required from Sauron")
	fs.DurationVar(&o.interval, "interval", 2*time.Second, "collection interval")
	fs.StringVar(&o.bind, "bind", "0.0.0.0", "bind address")
	fs.Parse(os.Args[2:])
	if o.interval < 500*time.Millisecond {
		o.interval = 500 * time.Millisecond
	}

	args := []string{"run", "--port", fmt.Sprint(o.port), "--interval", o.interval.String(), "--bind", o.bind}
	if o.token != "" {
		args = append(args, "--token", o.token)
	}
	cfg := &service.Config{
		Name:        "nazgul",
		DisplayName: "Nazgul Monitoring Agent",
		Description: "Reports hardware, Docker and Proxmox stats to Sauron.",
		Arguments:   args,
		Option: service.KeyValue{
			"Restart":          "always",
			"OnFailure":        "restart",
			"DelayedAutoStart": false,
			"KeepAlive":        true,
			"RunAtLoad":        true,
		},
	}

	prg := &program{opts: o}
	s, err := service.New(prg, cfg)
	if err != nil {
		log.Fatal(err)
	}

	switch cmd {
	case "run":
		if err := s.Run(); err != nil {
			log.Fatal(err)
		}
	case "install", "uninstall", "start", "stop", "restart":
		if err := service.Control(s, cmd); err != nil {
			log.Fatalf("%s failed: %v", cmd, err)
		}
		fmt.Printf("nazgul: %s ok\n", cmd)
	case "status":
		st, err := s.Status()
		if err != nil {
			log.Fatal(err)
		}
		names := map[service.Status]string{service.StatusRunning: "running", service.StatusStopped: "stopped"}
		if n, ok := names[st]; ok {
			fmt.Println(n)
		} else {
			fmt.Println("unknown")
		}
	case "version", "--version", "-v":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
}
