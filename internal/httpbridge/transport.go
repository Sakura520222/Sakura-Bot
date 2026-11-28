// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpbridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// Transport connects a request to a handler in the same process. A pipe keeps
// the response streaming and releases a blocked writer when the client leaves.
type Transport struct {
	Handler func() http.Handler
}

func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var handler http.Handler
	if t.Handler != nil {
		handler = t.Handler()
	}
	if handler == nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, http.ErrServerClosed
	}
	reader, writer := io.Pipe()
	ready := make(chan *http.Response, 1)
	response := &responseWriter{header: make(http.Header), body: reader, pipe: writer, ready: ready}
	stop := context.AfterFunc(req.Context(), func() { _ = reader.CloseWithError(req.Context().Err()) })
	go func() {
		defer stop()
		if req.Body != nil {
			defer req.Body.Close()
		}
		defer func() {
			if recover() != nil {
				if response.status == 0 {
					ready <- nil
				}
				_ = writer.CloseWithError(errors.New("internal handler failed"))
				return
			}
			response.Flush()
			_ = writer.Close()
		}()
		handler.ServeHTTP(response, req)
	}()
	select {
	case reply := <-ready:
		if reply == nil {
			_ = reader.Close()
			return nil, errors.New("internal handler failed")
		}
		return reply, nil
	case <-req.Context().Done():
		_ = reader.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	}
}

type responseWriter struct {
	header http.Header
	status int
	body   io.ReadCloser
	pipe   *io.PipeWriter
	ready  chan<- *http.Response
}

func (w *responseWriter) Header() http.Header { return w.header }

func (w *responseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ready <- &http.Response{
		Status: strconv.Itoa(status) + " " + http.StatusText(status), StatusCode: status,
		Header: w.header.Clone(), Body: w.body, ContentLength: -1,
	}
}

func (w *responseWriter) Flush() { w.WriteHeader(http.StatusOK) }

func (w *responseWriter) Write(data []byte) (int, error) {
	w.Flush()
	return w.pipe.Write(data)
}
