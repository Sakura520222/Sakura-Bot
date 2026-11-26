// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
)

type platformPricingModel = config.PricingModel

func (s *Server) platformPricingModels() ([]platformPricingModel, error) {
	if s.deps.Config == nil {
		return []platformPricingModel{}, nil
	}
	return s.deps.Config.PricingModels()
}
func (s *Server) isConfiguredPriceModel(model string) (bool, error) {
	options, err := s.platformPricingModels()
	for _, o := range options {
		if o.Model == model {
			return true, nil
		}
	}
	return false, err
}
func (s *Server) handleV1PricingCatalog(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	items, err := s.platformPricingModels()
	if err != nil {
		writeV1Error(w, 503, "MODEL_CATALOG_UNAVAILABLE", "暂时无法读取模型池", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}
