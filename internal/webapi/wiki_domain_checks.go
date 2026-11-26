// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"net"
	"time"
)

func (s *Server) RunWikiDomainChecks(ctx context.Context) error {
	if s.domainOrigin() == nil || s.deps.WikiSpaces == nil {
		return nil
	}
	lookup := s.deps.WikiDomainLookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	for ctx.Err() == nil {
		progressed, e := s.deps.WikiSpaces.CheckNextDomain(ctx, lookup)
		if e != nil && ctx.Err() == nil {
			s.logger.Warn("Wiki 域名验证暂缓", "error", e)
		}
		delay := time.Minute
		if progressed && e == nil {
			delay = 100 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
	return nil
}
