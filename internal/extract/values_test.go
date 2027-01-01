package extract_test

import (
	"reflect"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func TestUnsupportedValues(t *testing.T) {
	al := extract.CitedSource{Path: "docs/AL8862.pdf", Excerpt: "VIN Input Voltage 5 60 V"}
	one := func(text string) []extract.CitedSource { return []extract.CitedSource{{Path: "s.md", Excerpt: text}} }
	yes := func() bool { return true }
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
		"calculated":  {"Calculated loss: 1.7 W.", []extract.CitedSource{al}, nil},
		"hesaplanan":  {"Hesaplanan kayıp 1.7 W.", []extract.CitedSource{al}, nil},
		"code block":  {"```\ndelay 7 ms\n```", []extract.CitedSource{al}, nil},
		"identifiers": {"Cortex-M4 and STM32G030 with SO-8 and PCB V2.", []extract.CitedSource{al}, nil},
		"no unit":     {"There are 12 sections.", []extract.CitedSource{al}, nil},
		// Wrong values from a correct quote.
		"damage limit as operating value": {"The JTF8540 operating voltage is 9 V.", one("The JTF8540 operating voltage is 3.3 V. Absolute maximum is 9 V."), []string{"9 V"}},
		"damage limit after a comma":      {"Operating voltage: 9 V", one("Operating voltage 3.3 V, absolute maximum 9 V"), []string{"9 V"}},
		"number of another unit":          {"The operating voltage is 9 V.", one("The operating voltage is 3.3 V after 9 minutes."), []string{"9 V"}},
		"value of another part":           {"The JTF8540 operating voltage is 9 V.", one("The JTF8540 operating voltage is 3.3 V. The JTF8541 uses 9 V."), []string{"9 V"}},
		"part named in the title":         {"# JTF8540 review\n\nIt runs on 9 V.", one("The JTF8540 runs on 3.3 V. The JTF8541 runs on 9 V."), []string{"9 V"}},
		"other sign":                      {"The operating voltage is 9 V.", one("The operating voltage is -9 V."), []string{"9 V"}},
		"minimum as maximum":              {"Input voltage is at most 5 V.", one("The minimum input voltage is 5 V."), []string{"5 V"}},
		"value of something else":         {"The output voltage is 5 V.", one("The input voltage is 5 V and the output voltage is 3.3 V."), []string{"5 V"}},
		"row of another part":             {"The LM5164 takes 65 V.", one("| Part | VIN |\n| --- | --- |\n| LM5164 | 100 V |\n| LGS54360 | 65 V |"), []string{"65 V"}},
		"column of another limit":         {"Input voltage is 60 V minimum.", one("| Parameter | Min | Max | Unit |\n| --- | --- | --- | --- |\n| Input voltage | 5 | 60 | V |"), []string{"60 V"}},
		"rounded too far":                 {"About 5 V.", one("The supply is 3.3 V."), []string{"5 V"}},
		"below a limits title":            {"Input voltage is 65 V.", []extract.CitedSource{{Excerpt: "Input voltage 65 V", BelowLimits: yes}}, []string{"65 V"}},
		// Right values must stay.
		"both values":                 {"The JTF8540 runs on 3.3 V. Its absolute maximum is 9 V.", one("The JTF8540 operating voltage is 3.3 V. Absolute maximum is 9 V."), nil},
		"damage limit named":          {"Mutlak sınır: 65 V", []extract.CitedSource{{Excerpt: "Input voltage 65 V", BelowLimits: yes}}, nil},
		"order code":                  {"The LM5164DDAR takes 100 V.", one("LM5164 input up to 100 V"), nil},
		"Turkish note, English table": {"- Giriş gerilimi 5 V ile 60 V arasında.", one("| Parameter | Min | Max | Unit |\n| --- | --- | --- | --- |\n| Input voltage | 5 | 60 | V |"), nil},
		"unit in the title cell":      {"Input is 60 V at most.", one("| Parameter | Max (V) |\n| --- | --- |\n| Input | 60 |"), nil},
		"unit in the label cell":      {"Input is 60 V.", one("| Input voltage (V) | 5 | 60 |"), nil},
		"three columns":               {"The threshold is -1.3 V at most.", one("VGS(th) Gate Threshold Voltage -0.5 -0.9 -1.3 V"), nil},
		"P-channel":                   {"VDS limit 30 V, ID 4 A", one("VDS = -30V, ID = -4.0A"), nil},
		"range in a cell":             {"Works from -0.3 V to 6 V.", one("| CTRL | -0.3 to 6 | V |"), nil},
		"range with one unit":         {"Use 33 µH to 100 µH.", one("values are in the ranges 33-100 μH"), nil},
		"end of a wrong range":        {"Input 5-90 V", one("Input 5-60 V"), []string{"90 V"}},
		"range with both units":       {"Input 5V-60V", one("5 V to 60 V"), nil},
		"cells below each other":      {"Forward current is 1000 mA at most, 700 mA typical.", one("Forward Current\nIF\n1000\nmA\nElectro-optical current\n700\nmA"), nil},
		"rounded":                     {"Yaklaşık 3 V düşer.", one("The drop is 2.9 V."), nil},
		"short form of maximum":       {"Current is 1.2 A.", one("valley current limit max. 1.2 A"), nil},
		"unit before the numbers":     {"Input is 60 V.", one("VIN Input voltage V 5 60"), nil},
		"reported once":               {"9 V, 9 V", []extract.CitedSource{al}, []string{"9 V"}},
		"unreadable digit":            {"Gain is 12 V.", []extract.CitedSource{{Excerpt: "1\uFFFD2 V"}}, []string{"12 V"}},
	} {
		if got := extract.UnsupportedValues(tc.body, tc.cited); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
