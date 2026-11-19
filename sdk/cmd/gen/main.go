// Command gen regenerates the ABI v1 Go messages and contract document from
// abi/v1/schema.json, or checks them byte-for-byte with -check. Run it from
// the sdk module root:
//
//	go run ./cmd/gen          # regenerate after editing schema.json
//	go run ./cmd/gen -check   # the gate: fail on any drift
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/LLM-4-People/millivolt/sdk/internal/gen"
)

func main() {
	schemaPath := flag.String("schema", "abi/v1/schema.json", "path to the canonical ABI schema")
	check := flag.Bool("check", false, "compare generated files byte-for-byte instead of writing")
	flag.Parse()
	var err error
	if *check {
		err = gen.Check(*schemaPath)
	} else {
		err = gen.Write(*schemaPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
	if *check {
		fmt.Println("gen: messages.go and contract.md match schema.json")
	} else {
		fmt.Println("gen: regenerated messages.go and contract.md")
	}
}
