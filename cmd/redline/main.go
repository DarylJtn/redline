package main

import (
	"os"
	"time"
	_ "time/tzdata" // late_window time zones must work without system zone files

	"github.com/croutoncreations/redline/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, time.Now))
}
