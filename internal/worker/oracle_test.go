package worker

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/paveg/similarity-go/internal/ast"
	"github.com/paveg/similarity-go/internal/config"
	"github.com/paveg/similarity-go/internal/similarity"
)

// TestSimilarityWorker_MatchesSerialOracle checks the parallel worker against the serial
// Detector.FindSimilarFunctions, which stays as the simple reference: on real source,
// with any worker count, both must find the same pairs with the same scores.
func TestSimilarityWorker_MatchesSerialOracle(t *testing.T) {
	result := ast.NewParser().ParseFiles([]string{
		"../ast/function.go",
		"../ast/parser.go",
		"../config/config.go",
		"../../testdata/samples/duplicate_functions.go",
		"../../testdata/samples/simple_functions.go",
	})
	if result.IsErr() {
		t.Fatal(result.Error())
	}
	functions := result.Unwrap().Functions
	if len(functions) < 20 {
		t.Fatalf("expected a corpus of at least 20 functions, got %d", len(functions))
	}

	const threshold = 0.7
	cfg := config.Default()
	want := pairs(similarity.NewDetectorWithConfig(threshold, cfg).FindSimilarFunctions(functions))
	if len(want) == 0 {
		t.Fatal("oracle found no pairs; the corpus no longer exercises matching")
	}

	for _, workers := range []int{1, 2, 3, 8} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			detector := similarity.NewDetectorWithConfig(threshold, cfg)
			matches, err := NewSimilarityWorker(detector, workers, threshold).FindSimilarFunctions(functions, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := pairs(matches); !slices.Equal(got, want) {
				t.Errorf("parallel pairs differ from serial oracle\n got: %v\nwant: %v", got, want)
			}
		})
	}
}

// pairs renders matches as sorted, order-independent strings.
func pairs(matches []similarity.Match) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		a, b := m.Function1, m.Function2
		if cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.StartLine, b.StartLine)) > 0 {
			a, b = b, a
		}
		out = append(out, fmt.Sprintf("%s:%d~%s:%d=%.6f", a.File, a.StartLine, b.File, b.StartLine, m.Similarity))
	}
	slices.Sort(out)

	return out
}
