// Command qumine-mirror serves only the trusted runtime artifact index.
// Deploy a single writer on a private network with a dedicated volume.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/qumine/server/dist"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:8090", "private HTTP listener")
	dir := flag.String("cache", "/cache", "private cache directory")
	manifest := flag.String("manifest", "/opt/qumine/versions.json", "trusted runtime pins")
	flag.Parse()
	pins, err := dist.LoadReleases(*manifest)
	if err != nil {
		log.Fatal(err)
	}
	m, err := dist.NewMirror(*dir, pins)
	if err != nil {
		log.Fatal(err)
	}
	s := http.Server{Addr: *addr, Handler: m, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Minute, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16384}
	log.Printf("Serving the verified inputs of %d runtime selections on %s", len(pins), *addr)
	log.Fatal(s.ListenAndServe())
}
