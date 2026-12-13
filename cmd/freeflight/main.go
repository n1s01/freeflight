// Command freeflight is an agent harness for the terminal that leaves the decisions to the model.
package main

import (
	"os"

	"github.com/n1s01/freeflight/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
