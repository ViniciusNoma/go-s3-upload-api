package idgen_test

import (
	"regexp"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/idgen"
)

func TestRandom_FormatAndUniqueness(t *testing.T) {
	gen := idgen.Random{}
	format := regexp.MustCompile(`^[0-9a-f]{32}$`)
	seen := map[string]bool{}

	for range 1000 {
		id := gen.NewID()
		if !format.MatchString(id) {
			t.Fatalf("id %q has an unexpected format", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id: %q", id)
		}
		seen[id] = true
	}
}
