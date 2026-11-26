// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package tg

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"strings"
	"time"
)

type MultipartFile struct {
	Field, Name string
	Size        int64
	Read        func(context.Context) ([]byte, error)
}

// CallMultipartOnce sends one Bot API request and reads one attachment at a
// time. The supplied sizes let us set Content-Length without buffering albums.
func (d *DirectBotAPI) CallMultipartOnce(ctx context.Context, token, method string, values map[string]any, files []MultipartFile, out any) error {
	token, method = strings.TrimSpace(token), strings.Trim(strings.TrimSpace(method), "/")
	if token == "" || method == "" || len(files) == 0 {
		return errors.New("invalid Telegram multipart request")
	}
	fields := make(map[string]string, len(values))
	for key, v := range values {
		if s, ok := v.(string); ok {
			fields[key] = s
		} else {
			data, err := json.Marshal(v)
			if err != nil {
				return err
			}
			fields[key] = string(data)
		}
	}
	work, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	form := multipart.NewWriter(writer)
	var headers multipartSize
	counter := multipart.NewWriter(&headers)
	if err := counter.SetBoundary(form.Boundary()); err != nil {
		return err
	}
	if err := writeTelegramMultipart(work, counter, fields, files, false); err != nil {
		return err
	}
	size := int64(headers)
	for _, file := range files {
		if file.Size <= 0 || file.Size > math.MaxInt64-size || file.Read == nil {
			return errors.New("invalid Telegram attachment size")
		}
		size += file.Size
	}
	go func() {
		_ = writer.CloseWithError(writeTelegramMultipart(work, form, fields, files, true))
	}()
	single := d.withoutRedirects()
	single.timeout = 2 * time.Minute
	return single.callHTTP(work, token, method, form.FormDataContentType(), reader, size, out)
}

type multipartSize int64

func (n *multipartSize) Write(p []byte) (int, error) {
	*n += multipartSize(len(p))
	return len(p), nil
}

func writeTelegramMultipart(ctx context.Context, w *multipart.Writer, fields map[string]string, files []MultipartFile, read bool) error {
	for name, value := range fields {
		if err := w.WriteField(name, value); err != nil {
			return err
		}
	}
	for _, f := range files {
		part, err := w.CreateFormFile(f.Field, f.Name)
		if err != nil {
			return err
		}
		if !read {
			continue
		}
		data, err := f.Read(ctx)
		if err != nil {
			return err
		}
		if int64(len(data)) != f.Size {
			return errors.New("Telegram attachment changed size")
		}
		if _, err = part.Write(data); err != nil {
			return err
		}
	}
	return w.Close()
}
