package main

import (
	"os"

	"github.com/FlintyLemming/ai-usage-agent/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
