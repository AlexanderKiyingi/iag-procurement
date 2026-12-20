// Package lpo draws a purchase order as the document a supplier works from.
//
// It knows nothing about the database: a Doc holds everything that is printed,
// and is what gets stored when an order is issued, so the same file can be made
// again years later whatever has changed since.
package lpo

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/jung-kurt/gofpdf"
)

// DejaVu carries the accented and African letters (ŋ, for one) that the PDF
// core fonts cannot draw. Only the letters used go into each file.
//
//go:embed fonts/DejaVuSansCondensed.ttf
var fontRegular []byte

//go:embed fonts/DejaVuSansCondensed-Bold.ttf
var fontBold []byte

// Company is the buyer as printed on the letterhead.
type Company struct {
	Name     string `json:"name,omitempty"`
	Address  string `json:"address,omitempty"`
	TIN      string `json:"tin,omitempty"`
	Phone    string `json:"phone,omitempty"`
	Email    string `json:"email,omitempty"`
	LogoHash string `json:"logoHash,omitempty"`
}

// Supplier is the seller as they were known when the order was issued.
type Supplier struct {
	Name    string `json:"name"`
	TIN     string `json:"tin,omitempty"`
	Contact string `json:"contact,omitempty"`
	Email   string `json:"email,omitempty"`
	Phone   string `json:"phone,omitempty"`
	Country string `json:"country,omitempty"`
}

// Line is one thing ordered.
type Line struct {
	Description string  `json:"description"`
	Code        string  `json:"code,omitempty"`
	Unit        string  `json:"unit,omitempty"`
	Qty         float64 `json:"qty"`
	Price       float64 `json:"price"`
}

// Approver is one signature. Name is "" when it was not recorded.
type Approver struct {
	Role     string `json:"role"`
	Name     string `json:"name,omitempty"`
	OnBehalf bool   `json:"onBehalf,omitempty"`
	At       string `json:"at"` // YYYY-MM-DD
}

// Doc is an order as printed.
type Doc struct {
	Number          string     `json:"number"`
	Title           string     `json:"title,omitempty"`
	Date            string     `json:"date"`                 // YYYY-MM-DD
	RequiredBy      string     `json:"requiredBy,omitempty"` // YYYY-MM-DD
	Currency        string     `json:"currency"`
	Total           float64    `json:"total"`
	Company         Company    `json:"company"`
	Supplier        Supplier   `json:"supplier"`
	DeliveryAddress string     `json:"deliveryAddress,omitempty"`
	DeliveryContact string     `json:"deliveryContact,omitempty"`
	DeliveryPhone   string     `json:"deliveryPhone,omitempty"`
	PaymentTerms    string     `json:"paymentTerms,omitempty"`
	PaymentMethod   string     `json:"paymentMethod,omitempty"`
	VAT             string     `json:"vat,omitempty"` // "", inclusive, exclusive, exempt
	Conditions      string     `json:"conditions,omitempty"`
	Lines           []Line     `json:"lines"`
	Approvers       []Approver `json:"approvers,omitempty"`
}

// Marks for an order that nobody may supply against.
const (
	MarkDraft     = "DRAFT, NOT VALID FOR SUPPLY"
	MarkRejected  = "REJECTED, NOT VALID FOR SUPPLY"
	MarkCancelled = "CANCELLED"
)

// Options are what may differ between two prints of the same Doc.
type Options struct {
	Revision int // 0 = not issued yet
	Mark     string
	LogoMime string
	Logo     []byte
}

// VATText is the sentence printed for a VAT setting, "" when unset.
func VATText(v string) string {
	return map[string]string{
		"inclusive": "Prices include VAT.",
		"exclusive": "Prices do not include VAT.",
		"exempt":    "VAT does not apply to this order.",
	}[v]
}

// clean drops what the PDF library cannot measure: control characters, and
// characters beyond the first Unicode plane (emoji), which make it panic.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case r < 32 || r == 127 || r == 0xFEFF:
			return -1
		case r > 0xFFFF:
			return '?'
		}
		return r
	}, strings.TrimSpace(s))
}

func day(s string) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	return t.Format("2 January 2006")
}

const (
	left, right, top, bottom = 15.0, 15.0, 14.0, 18.0
	width                    = 210 - left - right
	lineH                    = 4.6
	family                   = "dejavu"
)

type page struct {
	*gofpdf.Fpdf
}

func (p page) font(style string, size float64) { p.SetFont(family, style, size) }
func (p page) ink()                            { p.SetTextColor(28, 36, 48) }
func (p page) grey()                           { p.SetTextColor(95, 105, 120) }

// room starts a new page when h does not fit on this one.
func (p page) room(h float64) bool {
	if p.GetY()+h <= 297-bottom {
		return false
	}
	p.AddPage()
	p.ink()
	return true
}

// para prints wrapped text of width w at x, going on to a new page as needed.
func (p page) para(x, w float64, text string) {
	for _, ln := range p.wrap(text, w) {
		p.room(lineH)
		p.SetX(x)
		p.CellFormat(w, lineH, ln, "", 1, "L", false, 0, "")
	}
}

// wrap splits text to a width. A blank line stays a blank line, and a word
// longer than the column is cut.
func (p page) wrap(text string, w float64) []string {
	var out []string
	for _, para := range strings.Split(clean(text), "\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			out = append(out, "")
			continue
		}
		out = append(out, p.SplitText(para, w)...)
	}
	return out
}

// Render makes the PDF.
func Render(d Doc, o Options) (out []byte, err error) {
	// The library panics on input it cannot lay out. One odd order must fail by
	// itself, not take the service down.
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("draw purchase order %s: %v", d.Number, r)
		}
	}()
	f := gofpdf.New("P", "mm", "A4", "")
	p := page{f}
	f.AddUTF8FontFromBytes(family, "", fontRegular)
	f.AddUTF8FontFromBytes(family, "B", fontBold)
	f.SetMargins(left, top, right)
	f.SetAutoPageBreak(false, bottom)
	f.SetCellMargin(0)
	f.AliasNbPages("")
	f.SetTitle("Local purchase order "+clean(d.Number), true)
	f.SetAuthor(clean(d.Company.Name), true)

	foot := clean(d.Number)
	if o.Revision > 0 {
		foot += fmt.Sprintf("  ·  Revision %d", o.Revision)
	}
	if o.Mark != "" {
		foot += "  ·  " + o.Mark
	}
	f.SetHeaderFuncMode(func() {
		if o.Mark != "" {
			p.font("B", 30)
			f.SetTextColor(190, 40, 40)
			f.SetAlpha(0.16, "Normal")
			f.TransformBegin()
			f.TransformRotate(40, 105, 148)
			w := f.GetStringWidth(o.Mark)
			f.Text(105-w/2, 150, o.Mark)
			f.TransformEnd()
			f.SetAlpha(1, "Normal")
		}
		p.ink()
		f.SetXY(left, top)
	}, true)
	f.SetFooterFunc(func() {
		f.SetY(-12)
		p.font("", 7.5)
		p.grey()
		f.SetX(left)
		f.CellFormat(width-30, 4, foot, "", 0, "L", false, 0, "")
		f.CellFormat(30, 4, fmt.Sprintf("Page %d of {nb}", f.PageNo()), "", 0, "R", false, 0, "")
		p.ink()
	})
	f.AddPage()
	p.ink()
	if o.Mark != "" {
		p.font("B", 10)
		f.SetTextColor(190, 40, 40)
		f.CellFormat(width, 6, o.Mark, "", 1, "L", false, 0, "")
		p.ink()
	}

	p.head(d, o)
	p.parties(d)
	p.lines(d)
	p.totals(d)
	p.terms(d)
	p.signatures(d, o)

	var buf bytes.Buffer
	if err := f.Output(&buf); err != nil {
		return nil, fmt.Errorf("draw purchase order %s: %w", d.Number, err)
	}
	return buf.Bytes(), nil
}

// head is the letterhead and, opposite, what this document is.
func (p page) head(d Doc, o Options) {
	y, x := p.GetY(), left
	if len(o.Logo) > 0 {
		opt := gofpdf.ImageOptions{ImageType: map[string]string{"image/jpeg": "JPG"}[o.LogoMime]}
		if opt.ImageType == "" {
			opt.ImageType = "PNG"
		}
		if info := p.RegisterImageOptionsReader("logo", opt, bytes.NewReader(o.Logo)); info != nil && info.Width() > 0 && info.Height() > 0 {
			h := 16.0
			w := h * info.Width() / info.Height()
			if w > 34 {
				w = 34
				h = w * info.Height() / info.Width()
			}
			p.ImageOptions("logo", left, y, w, h, false, opt, 0, "")
			x += w + 4
		}
	}
	const mid = 112.0
	p.SetXY(x, y)
	p.font("B", 12)
	for _, ln := range p.wrap(d.Company.Name, mid-x) {
		p.SetX(x)
		p.CellFormat(mid-x, 5.6, ln, "", 1, "L", false, 0, "")
	}
	p.font("", 8.5)
	for _, s := range []string{d.Company.Address, label("TIN", d.Company.TIN), label("Phone", d.Company.Phone), label("Email", d.Company.Email)} {
		if s != "" {
			p.para(x, mid-x, s)
		}
	}
	bottomLeft := p.GetY()
	if len(o.Logo) > 0 && bottomLeft < y+17 {
		bottomLeft = y + 17
	}

	const rx = 116.0
	p.SetXY(rx, y)
	p.font("B", 13)
	p.CellFormat(left+width-rx, 6.5, "LOCAL PURCHASE ORDER", "", 1, "R", false, 0, "")
	row := func(k, v string, bold bool) {
		if v == "" {
			return
		}
		p.SetX(rx)
		p.font("", 8.5)
		p.grey()
		p.CellFormat(26, 5, k, "", 0, "L", false, 0, "")
		p.ink()
		if bold {
			p.font("B", 9.5)
		}
		p.CellFormat(left+width-rx-26, 5, v, "", 1, "R", false, 0, "")
	}
	p.Ln(1)
	row("LPO number", clean(d.Number), true)
	if o.Revision > 0 {
		rev := fmt.Sprint(o.Revision)
		if o.Revision > 1 {
			rev += fmt.Sprintf(", replaces revision %d", o.Revision-1)
		}
		row("Revision", rev, false)
	}
	row("Date", day(d.Date), false)
	if d.RequiredBy != "" {
		row("Required by", day(d.RequiredBy), false)
	}
	if p.GetY() < bottomLeft {
		p.SetY(bottomLeft)
	}
	p.Ln(3)
	p.rule()
	p.Ln(3)
}

func label(k, v string) string {
	if v = strings.TrimSpace(v); v == "" {
		return ""
	}
	return k + ": " + v
}

func (p page) rule() {
	p.SetDrawColor(200, 206, 214)
	p.SetLineWidth(0.2)
	p.Line(left, p.GetY(), left+width, p.GetY())
}

func (p page) heading(x, w float64, s string) {
	p.SetX(x)
	p.font("B", 8)
	p.grey()
	p.CellFormat(w, 5, strings.ToUpper(s), "", 1, "L", false, 0, "")
	p.ink()
	p.font("", 9)
}

// parties is the supplier beside where the goods go.
func (p page) parties(d Doc) {
	const gap = 8.0
	col := (width - gap) / 2
	y := p.GetY()
	p.heading(left, col, "Supplier")
	p.font("B", 9.5)
	p.para(left, col, d.Supplier.Name)
	p.font("", 9)
	for _, s := range []string{label("TIN", d.Supplier.TIN), label("Contact", d.Supplier.Contact), label("Phone", d.Supplier.Phone), label("Email", d.Supplier.Email), d.Supplier.Country} {
		if s != "" {
			p.para(left, col, s)
		}
	}
	end := p.GetY()
	p.SetY(y)
	x := left + col + gap
	p.heading(x, col, "Deliver to")
	if strings.TrimSpace(d.DeliveryAddress) == "" {
		p.para(x, col, "As agreed with the buyer")
	} else {
		p.para(x, col, d.DeliveryAddress)
	}
	for _, s := range []string{label("Contact", d.DeliveryContact), label("Phone", d.DeliveryPhone)} {
		if s != "" {
			p.para(x, col, s)
		}
	}
	if p.GetY() < end {
		p.SetY(end)
	}
	p.Ln(4)
	if t := clean(d.Title); t != "" {
		p.font("", 9)
		p.para(left, width, "For: "+t)
		p.Ln(2)
	}
}

// Columns: number, description, quantity, unit, unit price, amount.
var cols = [6]float64{8, 76, 20, 18, 28, 30}

func (p page) lineHead(cur string) {
	p.font("B", 8)
	p.SetFillColor(238, 241, 245)
	p.SetX(left)
	for i, h := range []string{"#", "Description", "Quantity", "Unit", "Unit price", "Amount (" + cur + ")"} {
		align := "L"
		if i == 2 || i > 3 {
			align = "R"
		}
		pad := h
		if i == 0 || i == 3 {
			pad = " " + h
		}
		if i == 5 {
			pad = h + " "
		}
		if i == 3 {
			pad = "   " + h
		}
		p.CellFormat(cols[i], 6, pad, "", 0, align, true, 0, "")
	}
	p.Ln(6)
	p.Ln(1)
	p.font("", 9)
}

func (p page) lines(d Doc) {
	cur := clean(d.Currency)
	p.lineHead(cur)
	for i, l := range d.Lines {
		desc := clean(l.Description)
		if c := clean(l.Code); c != "" {
			desc += "\n" + c
		}
		wrapped := p.wrap(desc, cols[1]-2)
		unit := p.wrap(l.Unit, cols[3]-4)
		// Keep a short line together; a very long one runs on.
		if h := float64(len(wrapped)) * lineH; h < 60 && p.room(h+1) {
			p.lineHead(cur)
		}
		for j, ln := range wrapped {
			if p.room(lineH) {
				p.lineHead(cur)
			}
			p.SetX(left)
			n, q, up, am, un := "", "", "", "", ""
			if j < len(unit) {
				un = "   " + unit[j]
			}
			if j == 0 {
				n, q, up, am = fmt.Sprintf(" %d", i+1), Qty(l.Qty), Money(l.Price, cur, true), Money(l.Qty*l.Price, cur, false)+" "
			}
			p.CellFormat(cols[0], lineH, n, "", 0, "L", false, 0, "")
			p.CellFormat(cols[1], lineH, ln, "", 0, "L", false, 0, "")
			p.CellFormat(cols[2], lineH, q, "", 0, "R", false, 0, "")
			p.CellFormat(cols[3], lineH, un, "", 0, "L", false, 0, "")
			p.CellFormat(cols[4], lineH, up, "", 0, "R", false, 0, "")
			p.CellFormat(cols[5], lineH, am, "", 1, "R", false, 0, "")
		}
		p.Ln(1)
		p.rule()
		p.Ln(1)
	}
}

func (p page) totals(d Doc) {
	p.room(22)
	cur := clean(d.Currency)
	p.Ln(1)
	p.font("B", 11)
	p.SetX(left)
	p.CellFormat(width, 6, "Total  "+cur+" "+Money(d.Total, cur, false)+" ", "", 1, "R", false, 0, "")
	p.font("", 9)
	p.para(left, width, "In words: "+Words(d.Total, cur))
	if v := VATText(d.VAT); v != "" {
		p.para(left, width, v)
	}
	p.Ln(3)
}

func (p page) terms(d Doc) {
	p.font("", 9)
	for _, s := range []string{label("Payment terms", d.PaymentTerms), label("Payment method", d.PaymentMethod)} {
		if s != "" {
			p.para(left, width, s)
		}
	}
	if strings.TrimSpace(d.PaymentTerms+d.PaymentMethod) != "" {
		p.Ln(3)
	}
	if strings.TrimSpace(d.Conditions) != "" {
		p.room(16)
		p.heading(left, width, "Conditions")
		p.font("", 8.5)
		p.para(left, width, d.Conditions)
		p.Ln(3)
	}
}

func (p page) signatures(d Doc, o Options) {
	if o.Revision > 0 {
		p.room(12 + 5*float64(len(d.Approvers)+1))
		p.heading(left, width, "Approved electronically")
		if len(d.Approvers) == 0 {
			p.para(left, width, "On "+day(d.Date))
		}
		for _, a := range d.Approvers {
			who := clean(a.Role)
			if n := clean(a.Name); n != "" {
				who = n + ", " + who
			}
			if a.OnBehalf {
				who += " (signed as stand-in)"
			}
			p.para(left, width, who+", "+day(a.At))
		}
		p.Ln(4)
	}
	p.room(26)
	p.heading(left, width, "Accepted by the supplier")
	p.Ln(8)
	w := (width - 12) / 3
	p.SetDrawColor(120, 130, 145)
	y := p.GetY()
	for i, s := range []string{"Name", "Signature and stamp", "Date"} {
		x := left + float64(i)*(w+6)
		p.Line(x, y, x+w, y)
		p.SetXY(x, y+1)
		p.font("", 8)
		p.grey()
		p.CellFormat(w, 4, s, "", 0, "L", false, 0, "")
	}
	p.ink()
}
