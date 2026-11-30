package money

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Runs the shared vectors (ADR-014): the same files are run by the Android and iOS money modules.
func TestConvertVectors(t *testing.T) {
	files, err := filepath.Glob("../../../../testdata/vectors/convert/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no convert vectors found: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Cases []struct {
				Name  string `json:"name"`
				Input struct {
					Amount       int64  `json:"amount"`
					Currency     string `json:"currency"`
					BaseCurrency string `json:"base_currency"`
					FxRate       string `json:"fx_rate"`
				} `json:"input"`
				Expected struct {
					AmountBase int64 `json:"amount_base"`
				} `json:"expected"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, c := range file.Cases {
			t.Run(filepath.Base(f)+"/"+c.Name, func(t *testing.T) {
				rate, ok := ParseDecimal(c.Input.FxRate)
				if !ok {
					t.Fatalf("bad fx_rate %q", c.Input.FxRate)
				}
				got, err := Convert(Money{Amount: c.Input.Amount, Currency: c.Input.Currency}, c.Input.BaseCurrency, rate)
				if err != nil {
					t.Fatal(err)
				}
				if got.Amount != c.Expected.AmountBase {
					t.Errorf("amount_base = %d, want %d", got.Amount, c.Expected.AmountBase)
				}
			})
		}
	}
}

func TestParseRate(t *testing.T) {
	for s, want := range map[string]bool{
		"1": true, "25400.12345678": true, "9999999999.5": true,
		"0": false, "0.000000001": false, "1.123456789": false, "10000000000": false, "-1": false, "1/3": false,
	} {
		if _, ok := ParseRate(s); ok != want {
			t.Errorf("ParseRate(%q) ok = %v, want %v", s, ok, want)
		}
	}
}
