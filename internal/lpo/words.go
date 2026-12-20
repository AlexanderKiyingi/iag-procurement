package lpo

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Qty prints a quantity with thousands separators and no needless decimals.
func Qty(v float64) string { return group(v, 0, 3) }

// Money prints an amount. Whole shillings carry no decimals; anything else has
// two, and a unit price as many as it needs up to four.
func Money(v float64, currency string, unitPrice bool) string {
	least, most := 2, 2
	if wholeCurrency[strings.ToUpper(currency)] && math.Abs(v-math.Round(v)) < 0.00005 {
		least, most = 0, 0
	} else if unitPrice {
		most = 4
	}
	return group(v, least, most)
}

// Currencies used without cents in practice.
var wholeCurrency = map[string]bool{"UGX": true, "RWF": true, "BIF": true, "TZS": true, "JPY": true, "": true}

func group(v float64, least, most int) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', most, 64)
	whole, frac, _ := strings.Cut(s, ".")
	for len(frac) > least && strings.HasSuffix(frac, "0") {
		frac = frac[:len(frac)-1]
	}
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if frac != "" {
		b.WriteString("." + frac)
	}
	if v < 0 && strings.Trim(b.String(), "0,.") != "" {
		return "-" + b.String()
	}
	return b.String()
}

var currencyWords = map[string][2]string{
	"UGX": {"Uganda shilling", "Uganda shillings"},
	"KES": {"Kenya shilling", "Kenya shillings"},
	"TZS": {"Tanzania shilling", "Tanzania shillings"},
	"RWF": {"Rwanda franc", "Rwanda francs"},
	"USD": {"US dollar", "US dollars"},
	"EUR": {"euro", "euros"},
	"GBP": {"pound sterling", "pounds sterling"},
}

var small = strings.Fields(`zero one two three four five six seven eight nine ten eleven twelve thirteen
	fourteen fifteen sixteen seventeen eighteen nineteen`)
var tens = strings.Fields(`- - twenty thirty forty fifty sixty seventy eighty ninety`)

func under1000(n int64) string {
	var parts []string
	if h := n / 100; h > 0 {
		parts = append(parts, small[h]+" hundred")
		if n%100 > 0 {
			parts = append(parts, "and")
		}
	}
	if r := n % 100; r >= 20 {
		w := tens[r/10]
		if r%10 > 0 {
			w += "-" + small[r%10]
		}
		parts = append(parts, w)
	} else if r > 0 {
		parts = append(parts, small[r])
	}
	return strings.Join(parts, " ")
}

// Words writes an amount the way it goes on a cheque:
// "One million two hundred thousand Uganda shillings only".
func Words(v float64, currency string) string {
	// Rounded the way the figures are, so the two never disagree by a cent.
	cents, err := strconv.ParseInt(strings.Replace(strconv.FormatFloat(math.Abs(v), 'f', 2, 64), ".", "", 1), 10, 64)
	if err != nil {
		return group(v, 2, 2) + " " + currency
	}
	n, c := cents/100, cents%100
	if n >= 1_000_000_000_000_000 {
		return group(v, 2, 2) + " " + currency
	}
	out := ""
	if n == 0 {
		out = small[0]
	}
	for _, s := range []struct {
		size int64
		name string
	}{{1_000_000_000_000, " trillion"}, {1_000_000_000, " billion"}, {1_000_000, " million"}, {1000, " thousand"}, {1, ""}} {
		k := n / s.size
		n %= s.size
		if k == 0 {
			continue
		}
		if s.size == 1 && k < 100 && out != "" {
			out += " and"
		}
		out = strings.TrimSpace(out + " " + under1000(k) + s.name)
	}
	names, ok := currencyWords[strings.ToUpper(strings.TrimSpace(currency))]
	if !ok {
		names = [2]string{currency, currency}
	}
	name := names[1]
	if cents/100 == 1 {
		name = names[0]
	}
	out = strings.TrimSpace(out + " " + name)
	if c > 0 {
		out += fmt.Sprintf(" and %02d/100", c)
	}
	if v < 0 {
		out = "minus " + out
	}
	return strings.ToUpper(out[:1]) + out[1:] + " only"
}
