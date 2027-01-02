package rbac

// Permission codes (Django-style dotted codenames).
const (
	ViewUser       = "auth.view_user"
	ChangeUser     = "auth.change_user"
	ViewGroup      = "auth.view_group"
	ChangeGroup    = "auth.change_group"
	ViewPermission = "auth.view_permission"
	ViewSeed       = "procurement.view_seed"
	AddRequisition = "procurement.add_requisition"
	// RequestPurchase lets a member of staff send a purchase request from
	// their own department's app (POST /requests). It asks; it approves nothing.
	RequestPurchase   = "procurement.request_purchase"
	ChangeRequisition = "procurement.change_requisition"
	DeleteRequisition = "procurement.delete_requisition"
	// Tiered requisition approval. These gate the amount-band signatures on
	// POST /requisitions/:id/approve; the matrix in requisition_approval_tiers
	// maps each band to one of these (or any other registered) permission.
	ApproveRequisitionTier1 = "procurement.approve_requisition_tier1"
	ApproveRequisitionTier2 = "procurement.approve_requisition_tier2"
	ApproveRequisitionTier3 = "procurement.approve_requisition_tier3"
	// ManageApprovalChains gates edits to the desk matrix in
	// requisition_approval_desks — who holds which desk, in what order, and
	// from what amount each engages. Changing it re-routes every future
	// approval, so it is deliberately separate from approving anything.
	ManageApprovalChains = "procurement.manage_approval_chains"
	// ManageFinanceApprovals is Finance's own right to set approval limits; its
	// holders set them here too.
	ManageFinanceApprovals = "finance.manage_approval_chains"
	// ConfirmMoneyApprovalChains confirms a change someone else made to a
	// chain that moves money (auth grants it to Finance's senior groups).
	ConfirmMoneyApprovalChains = "finance.confirm_money_approval_chains"
	// ChargeOtherDept exempts a requisition from the budget/department match
	// (decision D2): its holder may charge another department's envelope.
	ChargeOtherDept = "procurement.charge_other_dept"
	// OverrideContractLimit lets its holder place an order past a supplier
	// contract's agreed price, quantity or value, by giving a written reason
	// that is kept on the order and in the audit trail. Held by nobody until
	// authentication grants it.
	OverrideContractLimit = "procurement.override_contract_limit"
	// Tiered purchase-order approval (decision D4): the same amount bands as
	// requisitions, mapped in purchase_order_approval_tiers.
	ApprovePurchaseOrderTier1 = "procurement.approve_purchase_order_tier1"
	ApprovePurchaseOrderTier2 = "procurement.approve_purchase_order_tier2"
	ApprovePurchaseOrderTier3 = "procurement.approve_purchase_order_tier3"
	AddPurchaseOrder          = "procurement.add_purchase_order"
	ChangePurchaseOrder       = "procurement.change_purchase_order"
	DeletePurchaseOrder       = "procurement.delete_purchase_order"
	AddVendor                 = "procurement.add_vendor"
	ChangeVendor              = "procurement.change_vendor"
	DeleteVendor              = "procurement.delete_vendor"
	AddItem                   = "procurement.add_item"
	ChangeItem                = "procurement.change_item"
	DeleteItem                = "procurement.delete_item"
	AddBudget                 = "procurement.add_budget"
	ChangeBudget              = "procurement.change_budget"
	DeleteBudget              = "procurement.delete_budget"
	ManageBudgetPeriod        = "procurement.manage_budget_period"
	// ViewPlans and ChangePlans gate the budget planning pages (migration
	// 045): objectives, weekly activities, budget work lines, procurement plan
	// items and quarterly caps. Which allocations a holder may see or edit is
	// further scoped by department inside the handlers.
	ViewPlans   = "procurement.view_plans"
	ChangePlans = "procurement.change_plans"
	AddRfq      = "procurement.add_rfq"
	ChangeRfq   = "procurement.change_rfq"
	DeleteRfq   = "procurement.delete_rfq"
	AddGrn      = "procurement.add_grn"
	ChangeGrn   = "procurement.change_grn"
	DeleteGrn   = "procurement.delete_grn"
	// AcceptService signs off work for any department. The requester and the
	// department head need no permission for their own.
	AcceptService = "procurement.accept_service"
	AddInvoice    = "procurement.add_invoice"
	ChangeInvoice = "procurement.change_invoice"
	DeleteInvoice = "procurement.delete_invoice"
	// ApproveInvoice gates POST /invoices/:id/approve, which enforces a cleared
	// three-way match before an invoice can be sent to finance for payment.
	ApproveInvoice = "procurement.approve_invoice"
	// AddSupplierReturn draws up, edits, sends, settles and cancels supplier
	// returns and raises claim notes; ApproveSupplierReturn approves one (a
	// second person than the one who drew it up).
	AddSupplierReturn     = "procurement.add_supplier_return"
	ApproveSupplierReturn = "procurement.approve_supplier_return"
	AddContract           = "procurement.add_contract"
	ChangeContract        = "procurement.change_contract"
	DeleteContract        = "procurement.delete_contract"
	ViewAPIAudit          = "audit.view_api_log"
	ViewInbox             = "procurement.view_inbox"
	EmitNotification      = "procurement.emit_notification"
	ViewOwnPO             = "procurement.view_own_po"
	ViewOwnInvoice        = "procurement.view_own_invoice"
	// Supplier portal tender (decision D6): invited RFQs and own quotes.
	ViewOwnRfq     = "procurement.view_own_rfq"
	SubmitOwnQuote = "procurement.submit_own_quote"
	// Supplier self-service (frontend plan D3, migration 047).
	AcknowledgeOwnPO      = "procurement.acknowledge_own_po"
	SubmitOwnInvoice      = "procurement.submit_own_invoice"
	SubmitOwnDeliveryNote = "procurement.submit_own_delivery_note"
	// ManageSupplierSettings gates the supplier rules (documents warn or
	// block, which supplier emails go out, reminders) and the list of
	// documents each supplier category must keep. Changing it can block
	// ordering or start emailing suppliers, so it is not a vendor edit.
	ManageSupplierSettings = "procurement.manage_supplier_settings"
)
