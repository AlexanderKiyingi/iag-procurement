package lpo

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
)

func sample(lines int) Doc {
	d := Doc{
		Number: "PO-2026-0042", Title: "Spares and repairs for roaster 1", Date: "2026-12-20", RequiredBy: "2027-01-15", Currency: "UGX",
		Company:         Company{Name: "Inspire Africa Group Ltd", Address: "Plot 1 Example Road\nKampala, Uganda", TIN: "1000000000", Phone: "+256 700 000000", Email: "buying@example.test"},
		Supplier:        Supplier{Name: "Société Générale d'Équipement Ŋoma & Sons", TIN: "1012345678", Contact: "José Ñandú", Phone: "+256 701 000000", Country: "Uganda"},
		DeliveryAddress: "Roasting plant, Gate 2\nNtungamo", DeliveryContact: "Stores desk", DeliveryPhone: "+256 702 000000",
		PaymentTerms: "30 days from delivery", PaymentMethod: "Bank transfer", VAT: "exclusive",
		Conditions: "1. Quote the LPO number on the delivery note and the invoice.\n\n2. Goods that do not match the order are returned at the supplier's cost.",
		Approvers:  []Approver{{Role: "Manager", Name: "Jane Doe", At: "2026-12-19"}, {Role: "Director", Name: "Łukasz Žižek", OnBehalf: true, At: "2026-12-20"}},
	}
	for i := 0; i < lines; i++ {
		l := Line{Description: fmt.Sprintf("Bearing 62%02d", i%100), Code: fmt.Sprintf("BRG-%04d", i), Unit: "pc", Qty: 12.5, Price: 1250.75}
		if i%7 == 3 {
			l.Description = "Repair of the drum seal, including removal of the old seal, cleaning of the housing, " + strings.Repeat("fitting ", 12) + "and a test run"
			l.Unit, l.Code = "visit", ""
		}
		d.Lines = append(d.Lines, l)
		d.Total += l.Qty * l.Price
	}
	return d
}

func testLogo(t *testing.T) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 120, 60))
	for x := 0; x < 120; x++ {
		for y := 0; y < 60; y++ {
			img.Set(x, y, color.NRGBA{120, 60, 20, uint8(x * 2)})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestRender(t *testing.T) {
	huge := sample(1)
	huge.Lines[0].Description = strings.Repeat("a very long description that goes on ", 300)
	huge.Conditions = strings.Repeat("Every delivery is checked on arrival. ", 600)
	odd := Doc{Number: "PO-1", Currency: "XAF", Lines: []Line{{Description: "Emoji 🚚 and \x00 control\tcharacters, " + strings.Repeat("x", 400)}}}
	for name, c := range map[string]struct {
		d     Doc
		o     Options
		pages int
	}{
		"issued":    {sample(4), Options{Revision: 1, Logo: testLogo(t), LogoMime: "image/png"}, 1},
		"revised":   {sample(60), Options{Revision: 2}, 3},
		"draft":     {sample(3), Options{Mark: MarkDraft}, 1},
		"cancelled": {sample(3), Options{Revision: 1, Mark: MarkCancelled}, 1},
		"huge":      {huge, Options{Revision: 1}, 3},
		"odd":       {odd, Options{}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := Render(c.d, c.o)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(b, []byte("%PDF-")) {
				t.Fatal("not a PDF")
			}
			if n := bytes.Count(b, []byte("/Type /Page\n")); n < c.pages {
				t.Errorf("pages = %d, want at least %d", n, c.pages)
			}
			if dir := os.Getenv("LPO_OUT"); dir != "" {
				if err := os.WriteFile(dir+"/lpo-"+name+".pdf", b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if _, err := Render(sample(1), Options{Logo: []byte("not an image")}); err == nil {
		t.Error("a broken logo must be an error, not a blank document")
	}
}

func TestWords(t *testing.T) {
	for _, c := range []struct {
		v         float64
		cur, want string
	}{
		{0, "UGX", "Zero Uganda shillings only"},
		{1, "USD", "One US dollar only"},
		{21, "UGX", "Twenty-one Uganda shillings only"},
		{115, "UGX", "One hundred and fifteen Uganda shillings only"},
		{1005, "UGX", "One thousand and five Uganda shillings only"},
		{1_200_000, "UGX", "One million two hundred thousand Uganda shillings only"},
		{2_345_678.5, "USD", "Two million three hundred and forty-five thousand six hundred and seventy-eight US dollars and 50/100 only"},
		{0.05, "USD", "Zero US dollars and 05/100 only"},
		{19.999, "KES", "Twenty Kenya shillings only"},
		{46903.125, "UGX", "Forty-six thousand nine hundred and three Uganda shillings and 12/100 only"}, // figures say .12
		{70, "XAF", "Seventy XAF only"},
	} {
		if got := Words(c.v, c.cur); got != c.want {
			t.Errorf("Words(%v, %s) = %q, want %q", c.v, c.cur, got, c.want)
		}
	}
}

func TestFigures(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{Qty(1200), "1,200"}, {Qty(12.5), "12.5"}, {Qty(0.125), "0.125"}, {Qty(10), "10"},
		{Money(1250000, "UGX", false), "1,250,000"}, {Money(1250.75, "UGX", false), "1,250.75"},
		{Money(1250, "USD", false), "1,250.00"}, {Money(0.1234, "USD", true), "0.1234"}, {Money(2.5, "USD", true), "2.50"},
		{Money(-5, "USD", false), "-5.00"},
	} {
		if c.got != c.want {
			t.Errorf("got %s, want %s", c.got, c.want)
		}
	}
}
