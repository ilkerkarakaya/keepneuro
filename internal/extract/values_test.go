package extract_test

import (
	"reflect"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func TestUnsupportedValues(t *testing.T) {
	al := extract.CitedSource{Path: "docs/AL8862.pdf", Excerpt: "VIN Input Voltage 5 60 V"}
	for name, tc := range map[string]struct {
		body  string
		cited []extract.CitedSource
		want  []string
	}{
		"unrelated evidence":     {"The regulator is certified for 9000 V.", []extract.CitedSource{{Path: "m.md", Excerpt: "Typical battery voltage is 3.3 V."}}, []string{"9000 V"}},
		"same value":             {"Runs at 3.3 V.", []extract.CitedSource{{Excerpt: "Typical battery voltage is 3.3 V."}}, nil},
		"unit in another column": {"- Input: 60 V max", []extract.CitedSource{al}, nil},
		"unit conversion":        {"Load is 500 mA at 0.4 MHz.", []extract.CitedSource{{Excerpt: "up to 0.5 A, fsw = 400kHz"}}, nil},
		"decimal comma":          {"Besleme 3,3 V.", []extract.CitedSource{{Excerpt: "supply 3.3 V"}}, nil},
		"thousands separator":    {"Life is 2000 h? 1500 Hz", []extract.CitedSource{{Excerpt: "1,500 Hz"}}, nil},
		"micro and ohm signs":    {"10 \u03bcF and 5 \u03a9", []extract.CitedSource{{Excerpt: "10 \u00b5F, 5 \u2126"}}, nil},
		"sign of a temperature":  {"Works from 40 °C.", []extract.CitedSource{{Excerpt: "-40 °C to 85 °C"}}, []string{"40 °C"}},
		"sign of a voltage":      {"VDS limit is 30 V.", []extract.CitedSource{{Excerpt: "VDS = -30V"}}, nil},
		"range":                  {"Input 5-60 V", []extract.CitedSource{{Excerpt: "5 V to 60 V"}}, nil},
		"wrong unit":             {"Draws 60 A.", []extract.CitedSource{al}, []string{"60 A"}},
		"another part": {"LM5164 accepts 60 V.", []extract.CitedSource{al, {Path: "docs/LM5164.pdf", Excerpt: "VIN 6 100 V"}},
			[]string{"60 V"}},
		"calculated":       {"Calculated loss: 1.7 W.", []extract.CitedSource{al}, nil},
		"hesaplanan":       {"Hesaplanan kayıp 1.7 W.", []extract.CitedSource{al}, nil},
		"code block":       {"```\ndelay 7 ms\n```", []extract.CitedSource{al}, nil},
		"identifiers":      {"Cortex-M4 and STM32G030 with SO-8 and PCB V2.", []extract.CitedSource{al}, nil},
		"no unit":          {"There are 12 sections.", []extract.CitedSource{al}, nil},
		"reported once":    {"9 V, 9 V", []extract.CitedSource{al}, []string{"9 V"}},
		"unreadable digit": {"Gain is 12 V.", []extract.CitedSource{{Excerpt: "1\uFFFD2 V"}}, []string{"12 V"}},
	} {
		if got := extract.UnsupportedValues(tc.body, tc.cited); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
