package retrieval

import (
	"math"
	"strings"
	"unicode"
)

// EstimateTokens returns a conservative token estimate for s: ceil(len(bytes)/3.5).
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return int(math.Ceil(float64(len(s)) / 3.5))
}

// NormalizeTokens splits identifiers (camelCase, separators, digit-letter boundaries),
// applies Turkish-safe ASCII folding, drops bilingual stopwords, and stems Turkish nominal suffixes
// strictly when Turkish context (diacritics or Turkish cue words) is present so English identifiers are never mangled.
func NormalizeTokens(text string) []string {
	trCtx := hasTurkishContext(text)
	var out []string
	forEachIdentRun(text, func(run []rune) {
		for _, part := range splitIdentifierRun(run) {
			folded, hasTR := foldRunes(part)
			if folded == "" || stopwords[folded] {
				continue
			}
			tok := stemTurkishNominal(folded, hasTR, trCtx)
			if tok != "" && !stopwords[tok] {
				out = append(out, tok)
			}
		}
	})
	return out
}

func hasTurkishContext(text string) bool {
	for _, r := range text {
		if _, ok := trFoldMap[r]; ok {
			return true
		}
	}
	for _, raw := range strings.Fields(text) {
		clean := strings.TrimFunc(raw, func(r rune) bool { return !unicode.IsLetter(r) })
		if clean == "" {
			continue
		}
		if trContextWords[strings.ToLower(clean)] {
			return true
		}
	}
	return false
}

// ExpandQueryVariants returns the normalized token plus any Turkish consonant softening/hardening variant.
func ExpandQueryVariants(tok string) []string {
	if tok == "" {
		return nil
	}
	out := []string{tok}
	if n := len(tok); n >= 4 && isASCIIAlpha(tok) {
		if alt, ok := map[byte]byte{'p': 'b', 'k': 'g', 'b': 'p', 'g': 'k'}[tok[n-1]]; ok {
			out = append(out, tok[:n-1]+string(alt))
		}
	}
	return out
}

func forEachIdentRun(text string, fn func([]rune)) {
	var run []rune
	for _, r := range text {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			run = append(run, r)
		} else if len(run) > 0 {
			fn(run)
			run = run[:0]
		}
	}
	if len(run) > 0 {
		fn(run)
	}
}

func splitIdentifierRun(run []rune) [][]rune {
	var parts [][]rune
	start := 0
	for i := 1; i < len(run); i++ {
		prev, cur := run[i-1], run[i]
		if (unicode.IsLower(prev) && unicode.IsUpper(cur)) ||
			(unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(run) && unicode.IsLower(run[i+1])) ||
			(unicode.IsDigit(prev) != unicode.IsDigit(cur)) {
			parts = append(parts, run[start:i])
			start = i
		}
	}
	return append(parts, run[start:])
}

var trFoldMap = map[rune]byte{
	'İ': 'i', 'ı': 'i', 'Ğ': 'g', 'ğ': 'g', 'Ü': 'u', 'ü': 'u',
	'Ş': 's', 'ş': 's', 'Ö': 'o', 'ö': 'o', 'Ç': 'c', 'ç': 'c',
}

func foldRunes(rs []rune) (string, bool) {
	var b strings.Builder
	b.Grow(len(rs))
	hasTR := false
	for _, r := range rs {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if folded, ok := trFoldMap[r]; ok {
			b.WriteByte(folded)
			hasTR = true
		} else if r == 'I' {
			b.WriteByte('i')
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String(), hasTR
}

func foldText(s string) string {
	f, _ := foldRunes([]rune(s))
	return f
}

type trSuffix struct {
	suf            string
	harmony, class byte // harmony: 'a'|'e'|0; class: 'v' vowel, 't' voiceless, 'd' voiced/vowel
	vowelStart     bool
	trOnly         bool // if true, require Turkish diacritic or Turkish query context so English words are never mangled
}

var trSuffixes = []trSuffix{
	{"lerimiz", 'e', 0, false, false}, {"larimiz", 'a', 0, false, false}, {"lerden", 'e', 0, false, false}, {"lardan", 'a', 0, false, false},
	{"lerine", 'e', 0, false, false}, {"larina", 'a', 0, false, false}, {"lerin", 'e', 0, false, false}, {"larin", 'a', 0, false, false},
	{"lerde", 'e', 0, false, false}, {"larda", 'a', 0, false, false}, {"leri", 'e', 0, false, false}, {"lari", 'a', 0, false, false},
	{"imiz", 0, 0, true, false}, {"umuz", 0, 0, true, false}, {"nden", 'e', 'v', false, false}, {"ndan", 'a', 'v', false, false},
	{"ler", 'e', 0, false, false}, {"lar", 'a', 0, false, false}, {"den", 'e', 'd', false, true}, {"dan", 'a', 'd', false, true},
	{"ten", 'e', 't', false, true}, {"tan", 'a', 't', false, true}, {"nin", 0, 'v', false, true}, {"nun", 0, 'v', false, true},
	{"in", 0, 0, true, true}, {"un", 0, 0, true, true}, {"im", 0, 0, true, true}, {"um", 0, 0, true, true},
	{"de", 'e', 'd', false, true}, {"da", 'a', 'd', false, true}, {"te", 'e', 't', false, true}, {"ta", 'a', 't', false, true},
	{"ne", 'e', 'v', false, true}, {"na", 'a', 'v', false, true}, {"ye", 'e', 'v', false, false}, {"ya", 'a', 'v', false, false},
	{"yi", 0, 'v', false, false}, {"yu", 0, 'v', false, false}, {"si", 0, 'v', false, true}, {"su", 0, 'v', false, true},
	{"i", 0, 0, true, true}, {"u", 0, 0, true, true}, {"e", 'e', 0, true, true}, {"a", 'a', 0, true, true},
}

func stemTurkishNominal(tok string, hasTR, trCtx bool) string {
	if len(tok) < 5 || !isASCIIAlpha(tok) {
		return tok
	}
	if !hasTR && (protectedEnglish[tok] || (tok[len(tok)-1] == 'e' && englishSilentE3[tok[len(tok)-3:]])) {
		return tok
	}
	for _, s := range trSuffixes {
		if s.trOnly && !hasTR && !trCtx {
			continue
		}
		if !strings.HasSuffix(tok, s.suf) {
			continue
		}
		stem := tok[:len(tok)-len(s.suf)]
		minStem := 4
		if len(s.suf) == 1 {
			minStem = 5
		}
		if len(stem) < minStem || !harmonyOK(stem, s.harmony) || !boundaryOK(stem[len(stem)-1], s.class) {
			continue
		}
		if s.vowelStart {
			if hard, ok := map[byte]byte{'b': 'p', 'g': 'k'}[stem[len(stem)-1]]; ok {
				stem = stem[:len(stem)-1] + string(hard)
			}
		}
		return stem
	}
	return tok
}

func harmonyOK(stem string, h byte) bool {
	if h == 0 {
		return true
	}
	for i := len(stem) - 1; i >= 0; i-- {
		if strings.IndexByte("aeiou", stem[i]) >= 0 {
			return (h == 'a' && stem[i] != 'e') || (h == 'e' && stem[i] != 'a')
		}
	}
	return false
}

func boundaryOK(ch, need byte) bool {
	return (need == 'v' && strings.IndexByte("aeiou", ch) >= 0) ||
		(need == 't' && strings.IndexByte("fstkchp", ch) >= 0) ||
		(need == 'd' && strings.IndexByte("fstkchp", ch) < 0) || need == 0
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func wordSet(s string) map[string]bool {
	fields := strings.Fields(s)
	m := make(map[string]bool, len(fields))
	for _, f := range fields {
		m[f] = true
	}
	return m
}

func buildGenericCodeWords(s string) map[string]bool {
	m := make(map[string]bool)
	for _, raw := range strings.Fields(s) {
		if f := foldText(raw); f != "" {
			m[f] = true
		}
		for _, t := range NormalizeTokens(raw) {
			m[t] = true
		}
	}
	return m
}

var (
	englishSilentE3 = wordSet(
		"ble ple dle tle gle cle fle ate ite ote ute ide ode ude ade age ive ine one une " +
			"ure ore ire are ere ace ice nce ase ise ize ose use gue que che rse lse rge nge " +
			"rce rve dge ake ike oke ame ime ome ape ipe ope ype ste nte lue sue tue rue")
	trContextWords = wordSet(
		"neden nasil nedir niye hangi nerede kac icin ile gibi olan olarak bu su veya ama fakat " +
			"ancak cunku eger ise var yok karar karari kararlari kural kurali kurallari dosya dosyasi " +
			"hata hatasi sorun sorunu cozum cozumu mimari politika politikasi gore karsilastir acikla " +
			"degisken fonksiyon satir")
	protectedEnglish = wordSet(
		"schema pragma metadata replica formula alpha delta extra infra quota plugin domain " +
			"origin margin admin login signin handler compiler controller installer scheduler " +
			"profiler bundler regular similar popular modular singular scalar medium custom " +
			"random bottom column checksum maximum minimum multi ascii emoji table state cache " +
			"parse store score scope route write title value issue queue sqlite create update " +
			"delete decode encode remote override status token module response lambda kotlin " +
			"dockerfile pipeline runtime database engine baseline container cluster server service")
	stopwords = wordSet(
		"merhaba selam nasilsin nasilsiniz lutfen tesekkur tesekkurler sagol evet hayir tamam " +
			"peki olur devam gunaydin bir bu su o ve veya ya da de ki mi mu icin ile gibi olan " +
			"olarak nasil nedir ne neden niye kim nerede hangi kac daha cok az en her tum butun " +
			"bazi hic ama fakat ancak cunku eger ise var yok et yap ol ben sen biz siz onlar " +
			"bana sana bunu sunu simdi bugun yarin dun saat " +
			"hello hi hey thanks thank please ok okay yes no sure continue ahead the a an and or " +
			"but for with without from into about this that these those what which who where when " +
			"how why is are was were be been being am do does did done have has had can could will " +
			"would should may might must you your we our they their it its me my i to of in on at " +
			"by as if then else so just also very too not all any some more most other new old " +
			"here there now today tomorrow yesterday time day good morning refactor loop " +
			"file files fix help format typo look show tell explain make get set " +
			"run use try see need want let us instead")
	genericCodeWords = buildGenericCodeWords(
		"add error errors handling handler update config parsing return nil empty slice slicing write unit test tests testing " +
			"rename variable remove sort json http yaml xml html csv url format lint typo comment comments import imports " +
			"refactor loop function method class file line lines change limit from string strings int bool struct bytes runes " +
			"map array list check print log debug clean move copy delete create make build run start stop " +
			"open close read save load init set get value values name path dir folder " +
			"before after between using commit message output input item items zero valid validate args arguments " +
			"writer reader buffer buffered exact length assert callback trailing space spaces whitespace duration " +
			"go internal fail failure want got command cli flag flags utf ascii hex base sync mutex defer panic recover " +
			"channel goroutine pointer true false const type interface package func break continue switch case default range select " +
			"biçimlendir düzenle ekle sil değiştir satır dosya değişken fonksiyon döngü sırala yorum " +
			// Words that ask for information without naming the subject.
			"described describe documented defined located mentioned mention covered cover covers discussed discuss decided decide " +
			"know tell give find information info details detail section part explained summarize summary overview question answer project " +
			"hakkında hakkındaki ilgili konu konusu konusunu yazıyor yazılı yazmış anlat anlatır anlatılıyor anlatılmış açıklar açıklama " +
			"bahset bahseder bahsediyor geçiyor bulur bulabilir bulunuyor göster gösterir söyle söyler ver verir verdik verildi alınmış ele " +
			"mısın misin musun müsün mıyız miyiz kısım kısmı kısmını kısmında bölüm bölümü bölümünü bölümünde bilgi bilgisi detay detayı detayları " +
			"özet özetle özetler proje projede projemizde belge belgede soru cevap")
)
