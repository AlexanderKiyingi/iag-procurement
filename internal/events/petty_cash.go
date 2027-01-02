package events

// TypePettyCashPaid is a petty cash voucher paid against its receipt. Finance
// books it: the department's expense, out of the petty cash float.
const TypePettyCashPaid = "procurement.petty_cash.paid"

// PettyCashPaid is the event's content; Amount is a decimal string.
type PettyCashPaid struct {
	VoucherID, VoucherNo, Dept, Supplier, Purpose, ReceiptNo, Currency, Amount string
}

// BuildPettyCashPaid builds the envelope, keyed by voucher.
func BuildPettyCashPaid(v PettyCashPaid) (key string, payload []byte, err error) {
	return marshalEnvelope(TypePettyCashPaid, v.VoucherID, map[string]any{
		"voucher_id": v.VoucherID, "voucher_no": v.VoucherNo, "dept": v.Dept, "supplier": v.Supplier,
		"purpose": v.Purpose, "receipt_no": v.ReceiptNo, "currency": v.Currency, "amount": v.Amount,
	})
}
