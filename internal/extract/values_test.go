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

// The number and the unit are right in all of these. What the note says about
// them is not what the source says.
func TestValueOfSomethingElseIsUnsupported(t *testing.T) {
	two := "The valve closes at 3 bar at 20 °C. The valve closes at 5 bar at 90 °C."
	table := "| Part | Temperature | Voltage |\n| --- | --- | --- |\n| JTF8540 | 25 °C | 3.3 V |\n| JTF8540 | 85 °C | 2.8 V |"
	columns := "| Parameter | 25 °C | 85 °C |\n| --- | --- | --- |\n| Supply voltage | 3.3 V | 2.8 V |"
	limits := "| Parameter | Min | Typ | Max | Unit |\n| --- | --- | --- | --- | --- |\n| Operating voltage | 2 | 3 | 4 | V |"
	for name, tc := range map[string]struct {
		source, wrong, right string
		bad                  []string
	}{
		"property":               {"The actuator input voltage is 9 V.", "The actuator output voltage is 9 V.", "The actuator input voltage is 9 V.", []string{"9 V"}},
		"property, Turkish":      {"Sürücünün giriş gerilimi 9 V olarak ölçüldü.", "Sürücünün çıkış gerilimi 9 V olarak ölçüldü.", "Sürücünün giriş gerilimi 9 V ölçüldü.", []string{"9 V"}},
		"property, translated":   {"The input voltage is 9 V.", "Çıkış gerilimi 9 V.", "Giriş gerilimi 9 V.", []string{"9 V"}},
		"property, unknown word": {"The tank pressure is 5 bar.", "The pump pressure is 5 bar.", "Tank pressure: 5 bar.", []string{"5 bar"}},
		"temperature of":         {"The storage temperature is 125 °C.", "The operating temperature is 125 °C.", "It can be stored at a storage temperature of 125 °C.", []string{"125 °C"}},
		"peak":                   {"The output delivers a peak current of 3 A.", "The continuous output current is 3 A.", "Peak output current: 3 A.", []string{"3 A"}},
		"typical as maximum":     {"The typical operating voltage is 3.3 V.", "The maximum operating voltage is 3.3 V.", "It typically runs on 3.3 V.", []string{"3.3 V"}},
		"typical, Turkish":       {"Tipik çalışma gerilimi 3,3 V değerindedir.", "Azami çalışma gerilimi 3,3 V değerindedir.", "Çalışma gerilimi tipik 3,3 V.", []string{"3,3 V"}},
		"plain as maximum":       {"The operating voltage of the board is 3.3 V.", "The maximum operating voltage is 3.3 V.", "The board runs on 3.3 V.", []string{"3.3 V"}},
		"maximum as typical":     {"The motor draws at most 4 A.", "The motor typically draws 4 A.", "The motor draws up to 4 A.", []string{"4 A"}},
		"column":                 {limits, "The maximum operating voltage is 3 V.", "The maximum operating voltage is 4 V.", []string{"3 V"}},
		"after the value":        {"The input takes 3 V min, 5 V typ and 6 V max.", "The maximum input is 5 V.", "The minimum input is 3 V.", []string{"5 V"}},
		"condition":              {two, "The valve closes at 3 bar at 90 °C.", "The valve closes at 5 bar at 90 °C.", []string{"3 bar", "90 °C"}},
		"condition first":        {two, "At 90 °C the valve closes at 3 bar.", "At 20 °C the valve closes at 3 bar.", []string{"90 °C", "3 bar"}},
		"condition, one clause":  {"It needs 3.3 V at 25 °C and 2.8 V at 85 °C.", "It needs 3.3 V at 85 °C.", "It needs 2.8 V at 85 °C.", []string{"3.3 V", "85 °C"}},
		"condition of a clause":  {"The supply is 3.3 V at 25 °C, and the fan starts at 85 °C.", "The supply is 3.3 V at 85 °C.", "The fan starts at 85 °C. The supply is 3.3 V.", []string{"3.3 V"}},
		"condition in a row":     {table, "The JTF8540 voltage is 3.3 V at 85 °C.", "The JTF8540 voltage is 2.8 V at 85 °C.", []string{"3.3 V", "85 °C"}},
		"condition in a title":   {columns, "Supply voltage is 3.3 V at 85 °C.", "Supply voltage is 2.8 V at 85 °C.", []string{"3.3 V", "85 °C"}},
		"condition, Turkish":     {"Akım 25 °C'de 2 A, 85 °C'de 1 A olur.", "Akım 85 °C'de 2 A olur.", "Akım 85 °C'de 1 A olur.", []string{"85 °C", "2 A"}},
		"load":                   {"Efficiency is 92 % at 1 A and 84 % at 3 A.", "Efficiency is 92 % at 3 A.", "Efficiency is 84 % at 3 A.", []string{"92 %", "3 A"}},
		"longer part number":     {"The JTF85400 voltage is 9 V.", "The JTF8540 voltage is 9 V.", "The JTF85400 voltage is 9 V.", []string{"9 V"}},
		"negated":                {"The operating voltage must not be 9 V.", "The operating voltage is 9 V.", "The operating voltage must not be 9 V.", []string{"9 V"}},
		"negated after":          {"A supply of 9 V is not allowed.", "The supply is 9 V.", "Never use a 9 V supply.", []string{"9 V"}},
		"negated, Turkish":       {"Besleme 9 V olmamalı.", "Besleme 9 V.", "Besleme 9 V olmamalıdır.", []string{"9 V"}},
		"replaced value":         {"Use 5 V instead of 9 V.", "Use 9 V.", "Use 5 V.", []string{"9 V"}},
		"replaced, Turkish":      {"Kartta 9 V yerine 5 V kullanılır.", "Kartta 9 V kullanılır.", "Kartta 5 V kullanılır.", []string{"9 V"}},
		"not above":              {"The input must not exceed 9 V.", "The minimum input is 9 V.", "The maximum input is 9 V.", []string{"9 V"}},
		"not above, Turkish":     {"Giriş gerilimi 9 V değerini aşmamalı.", "Giriş gerilimi en az 9 V.", "Giriş gerilimi en fazla 9 V.", []string{"9 V"}},
		"not below":              {"The battery should not fall below 3 V.", "The maximum battery voltage is 3 V.", "The minimum battery voltage is 3 V.", []string{"3 V"}},
		"guess next to a claim":  {"The operating voltage is 3.3 V.", "The operating voltage is 97 V. Estimated power is 5 W.", "The operating voltage is 3.3 V. Estimated power is 5 W.", []string{"97 V"}},
		"guess after a comma":    {"The operating voltage is 3.3 V.", "The operating voltage is 97 V, estimated power is 5 W.", "The operating voltage is 3.3 V, estimated power is 5 W.", []string{"97 V"}},
		"computer":               {"The computer runs on 12 V.", "The computer runs on 97 V.", "The computer runs on 12 V.", []string{"97 V"}},
		"limit of another value": {"The input voltage is 5 V. Absolute maximum is 9 V.", "Input voltage is 9 V, absolute maximum is 9 V.", "Input voltage is 5 V, absolute maximum is 9 V.", []string{"9 V"}},
		"capital after and":      {"Supply 5 V at 2 A and Input 9 V at 1 A.", "Supply 5 V at 1 A.", "Input 9 V at 1 A.", []string{"5 V", "1 A"}},
		"dimension":              {"The board width is 35 mm.", "The board length is 35 mm.", "Width of the board: 35 mm.", []string{"35 mm"}},
	} {
		cited := []extract.CitedSource{{Path: "docs/source.md", Excerpt: tc.source}}
		if got := extract.UnsupportedValues(tc.wrong, cited); !reflect.DeepEqual(got, tc.bad) {
			t.Errorf("%s: wrong note: got %q, want %q", name, got, tc.bad)
		}
		if got := extract.UnsupportedValues(tc.right, cited); got != nil {
			t.Errorf("%s: right note: got %q", name, got)
		}
	}
}

// Careful notes must not lose their values.
func TestSupportedValuesStay(t *testing.T) {
	for source, note := range map[string]string{
		"| 1210 | 4.7 µF/100 V X7R | 48 V bulk |":                                     "The input has 4.7 µF, 100 V capacitors.",
		"The measured switching frequency is 1 MHz.":                                  "We measured 1 MHz, not the 400 kHz of the older board. Its frequency is 1 MHz.",
		"The junction limit is 150 °C.":                                               "This is the case temperature, do not compare it to the junction limit of 150 °C.",
		"Variants differ in the DNP (Do Not Populate) list and 0 Ω jumpers.":          "0 Ω jumpers select the variant.",
		"Forward Current I\nF\n1000\nmA -\nPulse Forward Current I\nFP\n2000\nmA":     "The forward current is 1000 mA at most.",
		"Input voltage 5 V to 60 V, output current up to 1.5 A, ambient up to 85 °C.": "It takes 5 V to 60 V, delivers up to 1.5 A, and works up to 85 °C.",
		"RDS(on) 50 mΩ at VGS 10 V, ID 4 A":                                           "RDS(on) is 50 mΩ at a VGS of 10 V.",
		"The LM5164 takes 6 V to 100 V at -40 °C to 125 °C.":                          "Giriş aralığı 6 V ile 100 V, sıcaklık -40 °C ile 125 °C.",
		"Calculated: 1.7 W":                 "Calculated loss: 1.7 W; 2.3 W. Loss calculated from the source: 4 W.",
		"| LM5164 | 100 V | 1 A | 125 °C |": "The LM5164 takes 100 V and 1 A, with a junction of 125 °C at most.",
	} {
		if got := extract.UnsupportedValues(note, []extract.CitedSource{{Path: "s.md", Excerpt: source}}); got != nil && !(len(got) == 1 && got[0] == "400 kHz") {
			t.Errorf("%q from %q: got %q", note, source, got)
		}
	}
}

// More sentences of other fields: source, wrong note, right note. Each group was
// written before the check was tried on it, and it missed a part of each.
func TestWrongAndRightNotesOfOtherFields(t *testing.T) {
	for _, c := range [][3]string{
		{"Maximum load is 50 kg on the upper shelf.", "Maximum load is 50 kg on the lower shelf.", "The upper shelf carries 50 kg at most."},
		{"API timeout is 30 s for reads and 60 s for writes.", "API timeout is 60 s for reads.", "API timeout for reads is 30 s."},
		{"The cache expires after 15 min. The session expires after 60 min.", "The session expires after 15 min.", "The cache expires after 900 s."},
		{"Cable length is up to 100 m without repeater.", "Cable length is up to 100 m with repeater.", "Cables can be up to 100 m long without a repeater."},
		{"Idle current is 5 mA.", "Active current is 5 mA.", "Idle current: 5 mA."},
		{"The gain is 20 dB at 1 kHz.", "The gain is 20 dB at 10 kHz.", "At 1000 Hz the gain is 20 dB."},
		{"Efficiency drops by 10 % above 60 °C.", "Efficiency rises by 10 % above 60 °C.", "Above 60 °C efficiency drops by 10 %."},
		{"Depolama sıcaklığı 125 °C.", "Çalışma sıcaklığı 125 °C.", "Storage temperature is 125 °C."},
		{"The LM317 drops 2 V. The LM337 drops 3 V.", "The LM337 drops 2 V.", "The LM317 drops 2 V."},
		{"Ripple is below 50 mV.", "Ripple is above 50 mV.", "Ripple stays under 50 mV."},
		{"The left motor draws 3 A.", "The right motor draws 3 A.", "The motor on the left draws 3 A."},
		{"R1 is 10 kΩ and R2 is 22 kΩ.", "R1 is 22 kΩ.", "R2 is 22 kΩ."},
		{"The fuse does not trip at 5 A.", "The fuse trips at 5 A.", "At 5 A the fuse does not trip."},
		{"5 V tolerant inputs are not available.", "Inputs are 5 V tolerant.", "Inputs are not 5 V tolerant."},
		{"Recommended output capacitor is 22 µF.", "Minimum output capacitor is 22 µF.", "Use a 22 µF output capacitor."},
		{"Min. sıcaklık -40 °C, maks. sıcaklık 85 °C.", "Min. sıcaklık 85 °C.", "En yüksek sıcaklık 85 °C."},
		{"At 24 V the motor draws 2 A.", "At 12 V the motor draws 2 A.", "The motor draws 2 A at 24 V."},
		{"VCC is 3.3 V. VBAT is 9 V.", "VCC is 9 V.", "VBAT is 9 V."},
		{"| Mode | Current |\n| --- | --- |\n| Sleep | 10 µA |\n| Run | 25 mA |", "Sleep current is 25 mA.", "Run current is 25 mA."},
		{"| Ürün | Ağırlık | Boy |\n|---|---|---|\n| Kutu A | 2 kg | 30 cm |\n| Kutu B | 5 kg | 60 cm |", "Kutu A ağırlığı 5 kg.", "Kutu B ağırlığı 5 kg."},
		{"Motor hızı 24 V beslemede 3000 rpm olur.", "Motor hızı 12 V beslemede 3000 rpm olur.", "24 V ile motor 3000 rpm döner."},
		{"Kapasite artışı %20 oldu, maliyet 5 kW azaldı.", "Kapasite 5 kW azaldı.", "Maliyet 5 kW azaldı."},
		{"The boiler outlet temperature is 80 °C.", "The boiler inlet temperature is 80 °C.", "Boiler outlet: 80 °C."},
		{"Sensor 1 reads 5 V, sensor 2 reads 3 V.", "Sensor 2 reads 5 V.", "Sensor 1 reads 5 V."},
		{"The heater turns on at 18 °C and turns off at 22 °C.", "The heater turns on at 22 °C.", "The heater turns off at 22 °C."},
		{"Write latency is 4 ms; read latency is 1 ms.", "Read latency is 4 ms.", "Write latency: 4 ms."},
		{"Kablo kesiti en az 2 mm olmalı.", "Kablo kesiti en fazla 2 mm olmalı.", "Kablo kesiti 2 mm veya üstü, en az 2 mm."},
		{"The 12 V rail supplies the fan, the 5 V rail supplies the logic.", "The 5 V rail supplies the fan.", "The fan gets 12 V."},
		{"Do not use cables longer than 3 m.", "Use cables longer than 3 m.", "Cables longer than 3 m are not allowed."},
		{"Testte 2 saat sonunda sıcaklık 71 °C ölçüldü.", "Testte 2 saat sonunda sıcaklık 91 °C ölçüldü.", "Ölçülen sıcaklık 71 °C."},
		{"Memory use peaks at 512 MB, on average 200 MB.", "Average memory use is 512 MB.", "Average memory use is 200 MB."},
		{"| Channel | Limit |\n|---|---|\n| Channel 1 | 2 A |\n| Channel 2 | 4 A |", "Channel 1 limit is 4 A.", "Channel 2 limit is 4 A."},
		{"The old board used 3.3 V, the new board uses 1.8 V.", "The new board uses 3.3 V.", "The new board uses 1.8 V."},
		{"Giriş akımı 2 A, çıkış akımı 5 A.", "Giriş akımı 5 A.", "Çıkış akımı 5 A."},
		{"Noise rises to 60 dB at 3000 rpm.", "Noise rises to 60 dB at 1000 rpm.", "At 3000 rpm the noise is 60 dB."},
		{"Uyku modunda 10 µA çeker, aktif modda 20 mA çeker.", "Aktif modda 10 µA çeker.", "Uyku modunda 10 µA çeker."},
		{"Torque is 3 J per turn; the limit is 5 J.", "The limit is 3 J.", "The limit is 5 J."},
		{"Maximum input voltage: 60 V. Maximum output voltage: 40 V.", "Maximum output voltage is 60 V.", "The output goes up to 40 V."},
		// Comparisons, two values of one unit, and tables in the note.
		{"JTF8540 output voltage must be < 5 V.", "JTF8540 output voltage must be > 5 V.", "JTF8540 output voltage must be < 5 V."},
		{"The JTF8540 output is 5 V at an input of 12 V. The JTF8540 output is 3 V at an input of 8 V.", "The JTF8540 output is 5 V at an input of 8 V.", "The JTF8540 output is 3 V at an input of 8 V."},
		{"The JTF8540 output current is 350 mA at 25 °C and 280 mA at 85 °C.", "The JTF8540 output current is 350 mA at 85 °C.", "The JTF8540 output current is 280 mA at 85 °C."},
		{"The JTF8540 operating voltage is 3.3 V.", "| Part | Operating voltage | Unit |\n| --- | --- | --- |\n| JTF8540 | 97 | V |", "| Part | Operating voltage | Unit |\n| --- | --- | --- |\n| JTF8540 | 3.3 | V |"},
		{"The JTF8540 minimum operating voltage is 5 V. The JTF8540 maximum operating voltage is 12 V.", "| Part | Minimum | Maximum |\n|---|---|---|\n| JTF8540 | 12 V | 5 V |", "| Part | Minimum | Maximum |\n|---|---|---|\n| JTF8540 | 5 V | 12 V |"},
		{"| Part | Output (V) | Input (V) |\n|---|---|---|\n| JTF8540 | 3 | 12 |", "The JTF8540 output is 3 V at an input of 8 V.", "The JTF8540 output is 3 V at an input of 12 V."},
		{"Keep the tank pressure <= 6 bar during filling.", "Keep the tank pressure >= 6 bar during filling.", "Tank pressure during filling: at most 6 bar."},
		{"Start-up requires more than 18 V.", "Start-up requires less than 18 V.", "Start-up needs a supply above 18 V."},
		{"Nem oranı %60'ın altında tutulmalıdır.", "Nem oranı %60'ın üzerinde tutulmalıdır.", "Nem oranı %60'ın altında kalmalı."},
		{"Kazan basıncı 3 bar'dan fazla olmamalıdır.", "Kazan basıncı en az 3 bar olmalıdır.", "Kazan basıncı en fazla 3 bar olmalıdır."},
		{"The pump must not run above 70 °C.", "The pump runs above 70 °C.", "The pump runs up to 70 °C."},
		{"The converter supplies an output of 24 V from an input of 48 V, and the spare one supplies an output of 12 V from an input of 36 V.", "The converter supplies an output of 24 V from an input of 36 V.", "The converter supplies an output of 12 V from an input of 36 V."},
		{"Giriş 230 V iken çıkış 24 V olur. Giriş 110 V iken çıkış 12 V olur.", "Giriş 110 V iken çıkış 24 V olur.", "Giriş 110 V iken çıkış 12 V olur."},
		{"The sensor range is 4 mA to 20 mA.", "The minimum sensor current is 20 mA.", "The maximum sensor current is 20 mA."},
		{"Çalışma sıcaklığı -20 °C ile 60 °C arasındadır.", "En düşük çalışma sıcaklığı 60 °C.", "En düşük çalışma sıcaklığı -20 °C."},
		{"| Mode | Current | Unit |\n|---|---|---|\n| Transmit | 120 | mA |\n| Receive | 15 | mA |", "| Mode | Current | Unit |\n|---|---|---|\n| Receive | 120 | mA |", "| Mode | Current | Unit |\n|---|---|---|\n| Receive | 15 | mA |"},
		{"The request limit is 2 MB. The response limit is 10 MB.", "| Direction | Limit |\n|---|---|\n| Request | 10 MB |\n| Response | 2 MB |", "| Direction | Limit |\n|---|---|\n| Request | 2 MB |\n| Response | 10 MB |"},
		{"Retry delay is 5 s in production and 1 s in tests.", "Retry delay is 5 s in tests.", "Retry delay in production is 5 s."},
		{"The device weighs 2 kg without battery.", "The device weighs 2 kg with battery.", "Without the battery the device weighs 2 kg."},
		{"Fırçasız motor 4 A çeker.", "Fırçalı motor 4 A çeker.", "Motor fırçasızdır ve 4 A çeker."},
		{"| Parametre | Min | Maks | Birim |\n|---|---|---|---|\n| Besleme | 9 | 36 | V |", "| Parametre | Min | Maks |\n|---|---|---|\n| Besleme | 36 V | 9 V |", "| Parametre | Min | Maks |\n|---|---|---|\n| Besleme | 9 V | 36 V |"},
		{"The cable carries 16 A at 30 °C and 11 A at 60 °C.", "The cable carries 16 A at 60 °C.", "The cable carries 11 A at 60 °C."},
		{"VIN > 9 V enables the charger.", "VIN < 9 V enables the charger.", "The charger is enabled above 9 V."},
		{"The queue must hold no more than 500 MB.", "The queue must hold at least 500 MB.", "The queue holds at most 500 MB."},
		{"Maximum input is 60 V.", "The input must be > 60 V.", "Inputs above 60 V damage the part."},
		{"Dış cihazın gürültüsü 48 dB, iç cihazın gürültüsü 30 dB.", "İç cihazın gürültüsü 48 dB.", "İç cihazın gürültüsü 30 dB."},
		{"Primary winding resistance is 12 Ω; secondary winding resistance is 3 Ω.", "| Winding | Resistance (Ω) |\n|---|---|\n| Primary | 3 |\n| Secondary | 12 |", "| Winding | Resistance (Ω) |\n|---|---|\n| Primary | 12 |\n| Secondary | 3 |"},
		{"The relay needs at least 10 V to close and drops out below 4 V.", "The relay drops out above 4 V.", "The relay drops out under 4 V."},
		{"Kompresör 8 bar üzerinde durur, 6 bar altında çalışır.", "Kompresör 6 bar üzerinde çalışır.", "Kompresör 6 bar altında çalışır."},
		{"The oven must stay under 240 °C while baking.", "The oven must stay over 240 °C while baking.", "While baking the oven must stay below 240 °C."},
		{"Deponun nemi %45 ile %55 arasında tutulur.", "Deponun nemi en az %55 olmalıdır.", "Deponun nemi en az %45 olmalıdır."},
		{"The upload limit is 20 MB and the download limit is 80 MB.", "| Transfer | Limit |\n|---|---|\n| Upload | 80 MB |", "| Transfer | Limit |\n|---|---|\n| Upload | 20 MB |"},
		{"An inlet of 6 bar gives an outlet of 2 bar. An inlet of 9 bar gives an outlet of 3 bar.", "An inlet of 9 bar gives an outlet of 2 bar.", "An inlet of 9 bar gives an outlet of 3 bar."},
		{"Batarya gerilimi 3 V'un altına düşmemelidir.", "Batarya gerilimi en fazla 3 V olmalıdır.", "Batarya gerilimi en az 3 V olmalıdır."},
		{"The wireless probe lasts 30 min; the wired probe lasts 90 min.", "The wired probe lasts 30 min.", "The wireless probe lasts 30 min."},
		{"| Size | Width | Height |\n|---|---|---|\n| Small | 30 cm | 45 cm |", "| Size | Width | Height |\n|---|---|---|\n| Small | 45 cm | 30 cm |", "| Size | Width | Height |\n|---|---|---|\n| Small | 30 cm | 45 cm |"},
		{"Ambient temperature: 0 °C to 40 °C.", "The maximum ambient temperature is 0 °C.", "The maximum ambient temperature is 40 °C."},
		{"Cihaz 12 V ile çalışır, 24 V ile çalışmaz.", "Cihaz 24 V ile çalışır.", "Cihaz 12 V ile çalışır."},
		{"Current draw: 2 A (heater on), 0.3 A (heater off).", "Current draw is 0.3 A with the heater on.", "Current draw is 0.3 A with the heater off."},
		{"The alarm fires when the level drops below 15 cm.", "The alarm fires when the level rises above 15 cm.", "The alarm fires below 15 cm."},
		{"Response time <= 200 ms.", "Response time >= 200 ms.", "Response time is at most 200 ms."},
		{"| Ölçüm | Değer | Birim |\n|---|---|---|\n| Tepe akım | 9 | A |\n| Sürekli akım | 4 | A |", "Sürekli akım 9 A.", "| Ölçüm | Değer | Birim |\n|---|---|---|\n| Sürekli akım | 4 | A |"},
		{"The spring holds 5 kg. With the bracket it holds 8 kg.", "Without the bracket it holds 8 kg.", "With the bracket the spring holds 8 kg."},
		{"Frekans 50 Hz iken hız 1500 rpm, 60 Hz iken 1800 rpm olur.", "Frekans 60 Hz iken hız 1500 rpm olur.", "Frekans 60 Hz iken hız 1800 rpm olur."},
		{"Charge at 0 °C to 45 °C, discharge at -20 °C to 60 °C.", "Discharge at 0 °C to 45 °C.", "Charge at 0 °C to 45 °C."},
		{"The beam weighs 12 kg per metre, 72 kg in total.", "The beam weighs 72 kg per metre.", "The beam weighs 72 kg in total."},
		{"Yakıt tüketimi şehir içinde 9 g, şehir dışında 6 g.", "Yakıt tüketimi şehir dışında 9 g.", "Yakıt tüketimi şehir dışında 6 g."},
		{"Do not charge the cell with more than 2 A.", "Charge the cell with more than 2 A.", "Charge the cell with at most 2 A."},
		{"| Test | Limit | Result |\n|---|---|---|\n| Leakage | 10 mA | 3 mA |", "| Test | Limit | Result |\n|---|---|---|\n| Leakage | 3 mA | 10 mA |", "| Test | Result |\n|---|---|\n| Leakage | 3 mA |"},
		{"The device weighs 2 kg without battery.", "The battery weighs 2 kg.", "Without battery the device weighs 2 kg."},
	} {
		cited := []extract.CitedSource{{Path: "s.md", Excerpt: c[0]}}
		if extract.UnsupportedValues(c[1], cited) == nil {
			t.Errorf("wrong note accepted: %q from %q", c[1], c[0])
		}
		if got := extract.UnsupportedValues(c[2], cited); got != nil {
			t.Errorf("right note refused: %q from %q: %q", c[2], c[0], got)
		}
	}
}

// A note that copies its source word for word is right.
func TestCopiedValuesStay(t *testing.T) {
	for _, text := range []string{
		"C=50 pF, 1.6 V ≤ VDDIO", "VDD ≤ 2.7 V", "1.1 V < supply < 1.5 V", "The efficiency is typically > 90 %.",
		"Target <5% rework rate. Typical defects: tombstoning 1–2%, bridging <0.5%.",
		"| Option | 1×4.7µF | 2×4.7µF |\n|---|---|---|\n| Cost | low | high |",
		"| LED | Tj @40°C |\n|---|---|\n| Red | 71 °C |", "> 5 V supply, quoted.", "<td>5 V</td><td>3 A</td>",
		"| Gate | Min | Max |\n|---|---|---|\n| Leakage | -0.3 to 6 V | <10 µA |",
	} {
		if got := extract.UnsupportedValues(text, []extract.CitedSource{{Path: "s.md", Excerpt: text}}); got != nil {
			t.Errorf("%q: got %q", text, got)
		}
	}
}

func TestShownValues(t *testing.T) {
	values := []string{"97 V", "60 %", "5 A", "9 V"}
	got := extract.ShownValues("| JTF8540 | 97 | V |\nNem %60 olur, 5 A çeker. There are 9 parts.", values)
	if want := []string{"97 V", "60 %", "5 A"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
