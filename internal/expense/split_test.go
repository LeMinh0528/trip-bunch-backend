package expense

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Runs the shared vectors (ADR-014): the same files are run by the Android and iOS money modules.
func TestSplitVectors(t *testing.T) {
	files, err := filepath.Glob("../../../testdata/vectors/split/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no split vectors found: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Cases []struct {
				Name     string       `json:"name"`
				Input    SplitRequest `json:"input"`
				Expected SplitResult  `json:"expected"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, c := range file.Cases {
			t.Run(filepath.Base(f)+"/"+c.Name, func(t *testing.T) {
				got, err := ComputeSplit(c.Input)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, c.Expected) {
					t.Errorf("got  %+v\nwant %+v", got, c.Expected)
				}
			})
		}
	}
}
