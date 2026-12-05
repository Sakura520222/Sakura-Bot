// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	_ "embed"
	"net/http"
)

const externalOpenAPIPath = "/api/v1/external/openapi.json"

//go:embed external_openapi.json
var externalOpenAPI []byte

func serveExternalOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet {
		_, _ = w.Write(externalOpenAPI)
	}
}
