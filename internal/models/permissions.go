package models

// PermissionDescriptor is posted to iag-authentication at startup.
type PermissionDescriptor struct {
	Name        string
	Description string
}

// PermissionDescriptors returns procurement domain permissions (excludes auth.* IAM).
func PermissionDescriptors() []PermissionDescriptor {
	return []PermissionDescriptor{
		{Name: "procurement.view_seed", Description: "Read master / seed API payloads"},
		{Name: "procurement.add_requisition", Description: "Create purchase requisitions"},
		{Name: "procurement.request_purchase", Description: "Send purchase requests to procurement from another department's app"},
		{Name: "procurement.change_requisition", Description: "Update purchase requisitions"},
		{Name: "procurement.delete_requisition", Description: "Delete purchase requisitions"},
		{Name: "procurement.approve_requisition_tier1", Description: "Approve requisitions at tier 1 (lowest amount band)"},
		{Name: "procurement.approve_requisition_tier2", Description: "Approve requisitions at tier 2 (mid amount band)"},
		{Name: "procurement.approve_requisition_tier3", Description: "Approve requisitions at tier 3 (highest amount band)"},
		{Name: "procurement.charge_other_dept", Description: "Charge a requisition to another department's budget"},
		{Name: "procurement.override_contract_limit", Description: "Place an order past a supplier contract's agreed price, quantity or value, with a written reason"},
		{Name: "procurement.approve_purchase_order_tier1", Description: "Approve purchase orders at tier 1 (lowest amount band)"},
		{Name: "procurement.approve_purchase_order_tier2", Description: "Approve purchase orders at tier 2 (mid amount band)"},
		{Name: "procurement.approve_purchase_order_tier3", Description: "Approve purchase orders at tier 3 (highest amount band)"},
		{Name: "procurement.add_purchase_order", Description: "Create purchase orders with lines"},
		{Name: "procurement.change_purchase_order", Description: "Update purchase orders"},
		{Name: "procurement.delete_purchase_order", Description: "Delete purchase orders"},
		{Name: "procurement.add_vendor", Description: "Create vendor records"},
		{Name: "procurement.change_vendor", Description: "Update vendor records"},
		{Name: "procurement.delete_vendor", Description: "Delete vendor records"},
		{Name: "procurement.add_item", Description: "Create catalog items"},
		{Name: "procurement.change_item", Description: "Update catalog items"},
		{Name: "procurement.delete_item", Description: "Delete catalog items"},
		{Name: "procurement.add_budget", Description: "Create budget envelopes"},
		{Name: "procurement.change_budget", Description: "Update budget envelopes"},
		{Name: "procurement.delete_budget", Description: "Delete budget envelopes"},
		{Name: "procurement.view_plans", Description: "Read work plans, budget work lines and procurement plans"},
		{Name: "procurement.change_plans", Description: "Edit work plans, budget work lines and procurement plans"},
		{Name: "procurement.add_rfq", Description: "Create requests for quotation"},
		{Name: "procurement.change_rfq", Description: "Update requests for quotation"},
		{Name: "procurement.delete_rfq", Description: "Delete requests for quotation"},
		{Name: "procurement.add_grn", Description: "Record goods receipts"},
		{Name: "procurement.change_grn", Description: "Update goods receipts"},
		{Name: "procurement.delete_grn", Description: "Delete goods receipts"},
		{Name: "procurement.add_invoice", Description: "Capture vendor invoices"},
		{Name: "procurement.change_invoice", Description: "Update vendor invoices"},
		{Name: "procurement.delete_invoice", Description: "Delete vendor invoices"},
		{Name: "procurement.add_supplier_return", Description: "Draw up, send, settle and cancel supplier returns; raise claim notes"},
		{Name: "procurement.approve_supplier_return", Description: "Approve supplier returns before the goods go back"},
		{Name: "procurement.accept_service", Description: "Sign off completed services for any department"},
		{Name: "procurement.manage_supplier_settings", Description: "Set the documents suppliers must have, the emails they receive and approval reminders"},
		{Name: "procurement.add_contract", Description: "Create vendor contracts"},
		{Name: "procurement.change_contract", Description: "Update vendor contracts"},
		{Name: "procurement.delete_contract", Description: "Delete vendor contracts"},
		{Name: "audit.view_api_log", Description: "Read HTTP audit entries"},
		// Procurement-local inbox (not iag-notifications); registered under service name "procurement".
		{Name: "procurement.view_inbox", Description: "Read in-app notification inbox"},
		{Name: "procurement.emit_notification", Description: "Trigger signal / email demos"},
		{Name: "procurement.view_own_po", Description: "View own purchase orders (vendor portal)"},
		{Name: "procurement.view_own_invoice", Description: "View own invoices (vendor portal)"},
		{Name: "procurement.view_own_rfq", Description: "View RFQs the vendor is invited to (vendor portal)"},
		{Name: "procurement.submit_own_quote", Description: "Submit or replace the vendor's own quote (vendor portal)"},
		{Name: "procurement.acknowledge_own_po", Description: "Accept or decline own purchase orders (vendor portal)"},
		{Name: "procurement.submit_own_invoice", Description: "Submit invoices against own purchase orders (vendor portal)"},
		{Name: "procurement.submit_own_delivery_note", Description: "Submit delivery notes against own purchase orders (vendor portal)"},
	}
}
