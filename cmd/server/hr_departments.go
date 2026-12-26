package main

import (
	"log"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"

	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/hrdept"
)

// newHRDepartments reads HR's departments with procurement's own service
// token (audience iag.erp). nil when UPSTREAM_ERP is unset.
func newHRDepartments(cfg *config.Config) *hrdept.Source {
	if cfg.UpstreamERP == "" {
		log.Printf("hr departments: UPSTREAM_ERP unset — department picker keeps free text")
		return nil
	}
	var token hrdept.TokenFunc
	if cfg.AuthTokenURL != "" && cfg.ServiceClientID != "" && cfg.ServiceClientSecret != "" {
		token = platformserviceauth.NewClient(platformserviceauth.Options{
			TokenURL:     cfg.AuthTokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceClientSecret,
			Audience:     "iag.erp",
		}).Token
	} else {
		log.Printf("hr departments: no service credentials — HR will refuse the read")
	}
	log.Printf("hr departments: reading from %s (check on save: %v)", cfg.UpstreamERP, cfg.DepartmentsFromHR)
	return hrdept.New(cfg.UpstreamERP, token, nil)
}
