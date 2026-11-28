// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package qaruntime

import (
	"context"
	"net/http"
	"sync/atomic"
)

// WikiLinks connects the assistant and main process's existing Wiki handlers.
// Set Research before starting the assistant.
type WikiLinks struct {
	Research  http.Handler
	assistant atomic.Pointer[assistantHandler]
}

func (w *WikiLinks) Assistant() http.Handler {
	h := w.assistant.Load()
	if h == nil {
		return nil
	}
	return h
}

func (w *WikiLinks) attachAssistant(ctx context.Context, handler http.Handler) func() {
	attached := &assistantHandler{lifetime: ctx, handler: handler}
	w.assistant.Store(attached)
	return func() { w.assistant.CompareAndSwap(attached, nil) }
}

type assistantHandler struct {
	lifetime context.Context
	handler  http.Handler
}

func (h *assistantHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	stop := context.AfterFunc(h.lifetime, cancel)
	defer stop()
	h.handler.ServeHTTP(w, req.WithContext(ctx))
}
