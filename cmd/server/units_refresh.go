package main

import (
	"context"
	"log/slog"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"
	"github.com/alvor-technologies/iag-platform-go/uom"

	"iag-procurement/backend/internal/config"
)

// startUnitsRefresher follows Finance's unit list (Finance owns units). It does
// nothing when UPSTREAM_FINANCE is unset, which leaves the built-in list.
func startUnitsRefresher(ctx context.Context, cfg *config.Config) {
	if cfg.UpstreamFinance == "" {
		return
	}
	var token uom.TokenFunc
	if cfg.AuthTokenURL != "" && cfg.ServiceClientID != "" && cfg.ServiceClientSecret != "" {
		token = platformserviceauth.NewClient(platformserviceauth.Options{
			TokenURL:     cfg.AuthTokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceClientSecret,
			Audience:     "iag.finance",
		}).Token
	}
	fetch := func(ctx context.Context) ([]uom.Unit, map[string]string, error) {
		return uom.FetchFinanceUnits(ctx, nil, cfg.UpstreamFinance, token)
	}
	go uom.RunRefresher(ctx, cfg.UnitsRefresh, fetch, slog.Default())
}
