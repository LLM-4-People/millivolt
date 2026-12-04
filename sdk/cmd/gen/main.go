// Command gen regenerates the ABI v1 Go messages, the contract document and
// the shared Log-line refusal vectors from abi/v1/schema.json, or checks them
// byte-for-byte with -check. Run it from
// the sdk module root:
//
//	go run ./cmd/gen          # regenerate after editing schema.json
//	go run ./cmd/gen -check   # the gate: fail on any drift
//
// With -skill it instead generates or checks the millivolt-plugin skill's
// factual references from their canonical owners across the repository (the
// ABI schema, docs/routes.md, the producer flags and the descriptor bounds):
//
//	go run ./cmd/gen -skill         # regenerate the skill references
//	go run ./cmd/gen -skill -check  # the gate: fail on any skill drift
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
	skill := flag.Bool("skill", false, "generate or check the millivolt-plugin skill references instead of the ABI files")
	flag.Parse()
	var err error
	switch {
	case *skill && *check:
		err = gen.CheckSkill(*schemaPath)
	case *skill:
		err = gen.WriteSkill(*schemaPath)
	case *check:
		err = gen.Check(*schemaPath)
	default:
		err = gen.Write(*schemaPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
	switch {
	case *skill && *check:
		fmt.Println("gen: skill references match their canonical owners")
	case *skill:
		fmt.Println("gen: regenerated the millivolt-plugin skill references")
	case *check:
		fmt.Println("gen: messages.go, contract.md and log_refusal_vectors.json match schema.json")
	default:
		fmt.Println("gen: regenerated messages.go, contract.md and log_refusal_vectors.json")
	}
}
