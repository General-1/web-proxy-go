// Data-warehouse (DW) node: keeps the employees and serves them over HTTP.
//
//	go run ./cmd/dw -addr :8081
//	go run ./cmd/dw -addr :8081 -peers http://localhost:8082,http://localhost:8083
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"webproxy/internal/dw"
)

func main() {
	addr := flag.String("addr", ":8081", "address to listen on")
	name := flag.String("name", "", "node name sent in X-Served-By (default dw-<port>)")
	peers := flag.String("peers", "", "comma-separated URLs of the other DW nodes, e.g. http://localhost:8082")
	syncEvery := flag.Duration("sync", 5*time.Second, "how often to pull changes from the peers (0 = only at startup)")
	delay := flag.Duration("delay", 0, "artificial processing time per request, to make caching and concurrency visible")
	flag.Parse()

	node := *name
	if node == "" {
		_, port, _ := net.SplitHostPort(*addr)
		node = "dw-" + port
	}
	log.SetPrefix("[" + node + "] ")
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	svc := dw.NewService(dw.NewStore())
	sync := dw.NewSync(node, splitList(*peers), svc)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Catch up with the peers before accepting clients, so a node that
	// restarts does not answer from an empty store.
	sync.PullAll(ctx)
	log.Printf("%d employee(s) loaded from peers", svc.Count())
	go sync.Run(ctx, *syncEvery)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           dw.NewHandler(node, svc, *delay),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	log.Printf("listening on %s, peers: %v, delay: %s", *addr, splitList(*peers), *delay)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	log.Print("stopped")
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimRight(strings.TrimSpace(part), "/"); part != "" {
			out = append(out, part)
		}
	}
	return out
}
