package main

import (
	"github.com/sqlc-dev/plugin-sdk-go/codegen"

	"github.com/srikrsna/sqlc/dyn"
)

func main() {
	codegen.Run(dyn.Generate)
}
