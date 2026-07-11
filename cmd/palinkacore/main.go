// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/tri3gubki/palinkacore/pkg/palinkacore"
)

var (
	defaultDataDir = func() string {
		configDir, err := os.UserConfigDir()
		if err != nil {
			log.Printf("could not get user config dir: %v, using current directory", err)
			return "."
		}
		return filepath.Join(configDir, "PalinkaCore")
	}()
	dataDir = flag.String("data-dir", defaultDataDir, "directory for storing configuration files")
	ipAddr  = flag.String("ipaddr", "0.0.0.0", "IP address to listen on")
	port    = flag.Int("port", -1, "port to listen on, overrides settings")
)

func main() {
	flag.Parse()

	if err := run(); err != nil {
		log.Fatalf("application returned an error: %v", err)
	}
}

func runApp(ctx context.Context) error {
	app, err := palinkacore.New(*dataDir, *ipAddr, *port)
	if err != nil {
		return fmt.Errorf("failed to initialize PalinkaCore: %w", err)
	}

	app.Start()

	<-ctx.Done()
	app.Stop()

	return nil
}
