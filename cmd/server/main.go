// Command server is the ScrewLogger LAN server: ingest API + health (M1).
// M2 adds the open query API, admin UI and dashboards.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"screwlogger/internal/server"
)

func main() {
	dbPath := flag.String("db", "screwlogger.db", "path to SQLite database")
	addr := flag.String("addr", ":8080", "listen address")
	enroll := flag.String("enroll", "", "enroll a device by name, print its one-time token, then exit")
	apikey := flag.String("apikey", "", "create an API key with this label, print it once, then exit")
	adminPassword := flag.String("admin-password", "", "admin password (empty generates a random one, logged once)")
	agentBinary := flag.String("agent-binary", "", "path to the agent binary to serve for auto-update (enables /v1/agent/*)")
	agentVersion := flag.String("agent-version", "", "version string for the served agent binary (required with -agent-binary)")
	enrollKeyFile := flag.String("enroll-key-file", "", "file holding the install key that ScrewLogger-Setup.exe uses to self-enroll PCs (enables POST /v1/enroll)")
	flag.Parse()

	store, err := server.OpenStore(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	if *enroll != "" {
		id, token, err := store.CreateDevice(*enroll)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("device_id: %s\ntoken (shown once, store hashed server-side): %s\n", id, token)
		return
	}

	if *apikey != "" {
		key, err := store.CreateAPIKey(*apikey)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("api key (shown once, store hashed server-side): %s\n", key)
		return
	}

	auth, plaintext, err := server.NewAdminAuth(*adminPassword)
	if err != nil {
		log.Fatal(err)
	}
	if *adminPassword == "" {
		log.Printf("admin password (auto-generated, shown once): %s", plaintext)
	}

	var rel *server.AgentRelease
	if *agentBinary != "" {
		rel, err = server.LoadAgentRelease(*agentVersion, *agentBinary)
		if err != nil {
			log.Fatalf("agent release: %v", err)
		}
		log.Printf("agent auto-update enabled: version=%s size=%d sha256=%s", rel.Version, rel.Size, rel.SHA256)
	}

	var opts []server.MuxOption
	if *enrollKeyFile != "" {
		b, err := os.ReadFile(*enrollKeyFile)
		if err != nil {
			log.Fatalf("enroll key: %v", err)
		}
		key := strings.TrimSpace(string(b))
		if key == "" {
			log.Fatalf("enroll key: %s is empty", *enrollKeyFile)
		}
		opts = append(opts, server.WithEnrollKey(key))
		log.Printf("PC self-enrollment enabled (install key from %s)", *enrollKeyFile)
	}

	mux := server.NewMux(store, auth, rel, opts...)

	log.Printf("screwlogger server listening on %s (db: %s)", *addr, *dbPath)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatal(err)
	}
}
