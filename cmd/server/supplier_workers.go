package main

import (
	"context"
	"log"
	"time"

	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/repo"
)

// startSupplierWorkers runs the timers behind supplier emails: queue "closes
// in 2 days" for open tenders, and send what is pending. Both are safe with
// several copies of the service running: the queue step dedupes on a key and
// the send step leases rows. Which emails go out at all is a setting, off by
// default, so this does nothing until someone switches a type on.
func startSupplierWorkers(ctx context.Context, svc *notifications.Service, proc *repo.Procurement) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var lastQueued, lastReminded time.Time
		for {
			if time.Since(lastReminded) > 15*time.Minute {
				if n, err := proc.RunApprovalReminders(ctx); err != nil {
					if ctx.Err() == nil {
						log.Printf("approval reminders: %v", err)
					}
				} else if n > 0 {
					log.Printf("approval reminders: wrote %d", n)
				}
				lastReminded = time.Now()
			}
			if time.Since(lastQueued) > 15*time.Minute {
				if n, err := proc.QueueClosingSoonTenders(ctx); err != nil {
					if ctx.Err() == nil {
						log.Printf("supplier emails: closing-soon check: %v", err)
					}
				} else if n > 0 {
					log.Printf("supplier emails: queued %d closing-soon message(s)", n)
				}
				lastQueued = time.Now()
			}
			if n, err := svc.DispatchSupplierMessages(ctx, 50); err != nil {
				if ctx.Err() == nil {
					log.Printf("supplier emails: %v", err)
				}
			} else if n > 0 {
				log.Printf("supplier emails: sent %d", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
