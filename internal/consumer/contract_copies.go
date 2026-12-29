package consumer

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/repo"
)

// govContractSynced carries a Contract Management governance contract whole,
// after every change to it; procurement keeps a copy of each as a supplier
// contract (migration 053). govContractRemoved follows a delete there.
const (
	govContractSynced  = "contracts.governance_contract.synced"
	govContractRemoved = "contracts.governance_contract.removed"
)

type govContractData struct {
	ContractID string      `json:"contractId"`
	Number     string      `json:"number"`
	Name       string      `json:"name"`
	Contractor string      `json:"contractor"`
	PartyID    string      `json:"partyId"`
	StartDate  string      `json:"startDate"`
	EndDate    string      `json:"endDate"`
	Value      json.Number `json:"value"`
	Currency   string      `json:"currency"`
	Status     string      `json:"status"`
	// Manager is nil from a Contract Management that does not send one yet.
	Manager *string `json:"managerName"`
	// Payments is nil from one that does not send them yet, or could not.
	Payments  *models.CMPaymentPosition `json:"paymentPosition"`
	UpdatedAt string                    `json:"updatedAt"`
}

// handleGovContractSynced creates or refreshes the copy. Malformed events are
// marked processed and dropped (retrying cannot fix them); database errors are
// returned so the message is retried.
func (c *Commercial) handleGovContractSynced(ctx context.Context, evt PlatformEvent) error {
	if evt.ID != "" {
		if done, err := c.procurement.IsEventProcessed(ctx, evt.ID); err != nil {
			return err
		} else if done {
			return nil
		}
	}
	in, ok := parseGovContract(evt.Data)
	if !ok {
		log.Printf("procurement: contract sync event %s has no contract id; dropped", evt.ID)
		return c.procurement.MarkEventProcessed(ctx, evt.ID)
	}
	id, changed, err := c.procurement.UpsertCMContractCopy(ctx, in)
	if err != nil {
		return err
	}
	if changed {
		log.Printf("procurement: contract %s from Contract Management copied as %s", in.Number, id)
	}
	return c.procurement.MarkEventProcessed(ctx, evt.ID)
}

func (c *Commercial) handleGovContractRemoved(ctx context.Context, evt PlatformEvent) error {
	if evt.ID != "" {
		if done, err := c.procurement.IsEventProcessed(ctx, evt.ID); err != nil {
			return err
		} else if done {
			return nil
		}
	}
	var data govContractData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.ContractID) == "" {
		return c.procurement.MarkEventProcessed(ctx, evt.ID)
	}
	if err := c.procurement.RemoveCMContractCopy(ctx, data.ContractID); err != nil {
		return err
	}
	return c.procurement.MarkEventProcessed(ctx, evt.ID)
}

// parseGovContract reads a synced event; ok is false without a contract id.
func parseGovContract(raw json.RawMessage) (repo.CMContractCopy, bool) {
	var d govContractData
	if err := json.Unmarshal(raw, &d); err != nil || strings.TrimSpace(d.ContractID) == "" {
		return repo.CMContractCopy{}, false
	}
	value, _ := d.Value.Float64()
	var at time.Time
	if s := strings.TrimSpace(d.UpdatedAt); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			at = t
		}
	}
	return repo.CMContractCopy{
		ContractID: strings.TrimSpace(d.ContractID), Number: d.Number, Name: d.Name,
		Contractor: d.Contractor, PartyID: d.PartyID, StartDate: d.StartDate, EndDate: d.EndDate,
		Value: value, Currency: d.Currency, Status: d.Status, UpdatedAt: at,
		ManagerName: d.Manager, Payments: d.Payments,
	}, true
}
