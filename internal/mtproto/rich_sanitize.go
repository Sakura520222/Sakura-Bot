// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"slices"

	"github.com/gotd/td/tg"
)

type richInputSanitizer struct {
	resolveUser             func(int64) (tg.InputUserClass, error)
	stripUnresolvedMentions bool
	seenUsers               map[int64]tg.InputUserClass
	users                   []tg.InputUserClass
	hadAuto                 bool
}

func sanitizeInputPageBlocks(
	blocks []tg.PageBlockClass,
	resolveUser func(int64) (tg.InputUserClass, error),
	stripUnresolvedMentions bool,
) ([]tg.PageBlockClass, []tg.InputUserClass, bool) {
	s := &richInputSanitizer{
		resolveUser:             resolveUser,
		stripUnresolvedMentions: stripUnresolvedMentions,
		seenUsers:               make(map[int64]tg.InputUserClass),
	}
	out, changed := s.blocks(blocks)
	if !changed {
		return slices.Clone(blocks), s.users, s.hadAuto
	}
	return out, s.users, s.hadAuto
}

func (s *richInputSanitizer) blocks(in []tg.PageBlockClass) ([]tg.PageBlockClass, bool) {
	var out []tg.PageBlockClass
	for i, b := range in {
		nb, changed := s.block(b)
		if changed && out == nil {
			out = slices.Clone(in)
		}
		if out != nil {
			out[i] = nb
		}
	}
	if out == nil {
		return in, false
	}
	return out, true
}

func (s *richInputSanitizer) caption(in tg.PageCaption) (tg.PageCaption, bool) {
	text, c1 := s.text(in.Text)
	credit, c2 := s.text(in.Credit)
	if !c1 && !c2 {
		return in, false
	}
	return tg.PageCaption{Text: text, Credit: credit}, true
}

func (s *richInputSanitizer) block(in tg.PageBlockClass) (tg.PageBlockClass, bool) {
	if in == nil {
		return nil, false
	}
	switch v := in.(type) {
	case *tg.PageBlockTitle:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockSubtitle:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockAuthorDate:
		t, changed := s.text(v.Author)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Author = t
		return &cp, true
	case *tg.PageBlockHeader:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockSubheader:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockKicker:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockParagraph:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockPreformatted:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockFooter:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockThinking:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading1:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading2:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading3:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading4:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading5:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockHeading6:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.PageBlockBlockquote:
		t, c1 := s.text(v.Text)
		c, c2 := s.text(v.Caption)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Text = t
		cp.Caption = c
		return &cp, true
	case *tg.PageBlockBlockquoteBlocks:
		bs, c1 := s.blocks(v.Blocks)
		c, c2 := s.text(v.Caption)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Blocks = bs
		cp.Caption = c
		return &cp, true
	case *tg.PageBlockPullquote:
		t, c1 := s.text(v.Text)
		c, c2 := s.text(v.Caption)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Text = t
		cp.Caption = c
		return &cp, true
	case *tg.PageBlockList:
		var items []tg.PageListItemClass
		for i, item := range v.Items {
			var ni tg.PageListItemClass = item
			changed := false
			switch it := item.(type) {
			case *tg.PageListItemText:
				t, _ := s.text(it.Text)
				ni = &tg.PageListItemBlocks{
					Checkbox: it.Checkbox,
					Checked:  it.Checkbox && it.Checked,
					Blocks:   []tg.PageBlockClass{&tg.PageBlockParagraph{Text: t}},
				}
				changed = true
			case *tg.PageListItemBlocks:
				bs, c := s.blocks(it.Blocks)
				if c {
					cp := *it
					cp.Blocks = bs
					ni = &cp
					changed = true
				}
			}
			if changed && items == nil {
				items = slices.Clone(v.Items)
			}
			if items != nil {
				items[i] = ni
			}
		}
		if items == nil {
			return in, false
		}
		cp := *v
		cp.Items = items
		return &cp, true
	case *tg.PageBlockOrderedList:
		var items []tg.PageListOrderedItemClass
		for i, item := range v.Items {
			var ni tg.PageListOrderedItemClass = item
			changed := false
			switch it := item.(type) {
			case *tg.PageListOrderedItemText:
				t, _ := s.text(it.Text)
				b := &tg.PageListOrderedItemBlocks{
					Checkbox: it.Checkbox,
					Checked:  it.Checkbox && it.Checked,
					Blocks:   []tg.PageBlockClass{&tg.PageBlockParagraph{Text: t}},
				}
				if num, ok := it.GetNum(); ok {
					b.SetNum(num)
				}
				if val, ok := it.GetValue(); ok {
					b.SetValue(val)
				}
				if typ, ok := it.GetType(); ok {
					b.SetType(typ)
				}
				ni = b
				changed = true
			case *tg.PageListOrderedItemBlocks:
				bs, c := s.blocks(it.Blocks)
				if c {
					cp := *it
					cp.Blocks = bs
					ni = &cp
					changed = true
				}
			}
			if changed && items == nil {
				items = slices.Clone(v.Items)
			}
			if items != nil {
				items[i] = ni
			}
		}
		if items == nil {
			return in, false
		}
		cp := *v
		cp.Items = items
		return &cp, true
	case *tg.PageBlockTable:
		title, cTitle := s.text(v.Title)
		var rows []tg.PageTableRow
		for rIdx, row := range v.Rows {
			var cells []tg.PageTableCell
			for cIdx, cell := range row.Cells {
				if ct, ok := cell.GetText(); ok {
					nt, cc := s.text(ct)
					if cc {
						if cells == nil {
							cells = slices.Clone(row.Cells)
						}
						cpCell := cell
						cpCell.SetText(nt)
						cells[cIdx] = cpCell
					}
				}
			}
			if cells != nil {
				if rows == nil {
					rows = slices.Clone(v.Rows)
				}
				rows[rIdx] = tg.PageTableRow{Cells: cells}
			}
		}
		if !cTitle && rows == nil {
			return in, false
		}
		cp := *v
		cp.Title = title
		if rows != nil {
			cp.Rows = rows
		}
		return &cp, true
	case *tg.PageBlockDetails:
		title, c1 := s.text(v.Title)
		bs, c2 := s.blocks(v.Blocks)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Title = title
		cp.Blocks = bs
		return &cp, true
	case *tg.PageBlockCollage:
		bs, c1 := s.blocks(v.Items)
		capVal, c2 := s.caption(v.Caption)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Items = bs
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockSlideshow:
		bs, c1 := s.blocks(v.Items)
		capVal, c2 := s.caption(v.Caption)
		if !c1 && !c2 {
			return in, false
		}
		cp := *v
		cp.Items = bs
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockPhoto:
		capVal, cCap := s.caption(v.Caption)
		_, hasURL := v.GetURL()
		_, hasWeb := v.GetWebpageID()
		if !cCap && !hasURL && !hasWeb {
			return in, false
		}
		return &tg.PageBlockPhoto{
			Spoiler: v.Spoiler,
			PhotoID: v.PhotoID,
			Caption: capVal,
		}, true
	case *tg.PageBlockVideo:
		capVal, cCap := s.caption(v.Caption)
		if !cCap {
			return in, false
		}
		cp := *v
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockAudio:
		capVal, cCap := s.caption(v.Caption)
		if !cCap {
			return in, false
		}
		cp := *v
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockDocument:
		capVal, cCap := s.caption(v.Caption)
		if !cCap {
			return in, false
		}
		cp := *v
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockCover:
		cover, changed := s.block(v.Cover)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Cover = cover
		return &cp, true
	case *tg.PageBlockMap:
		capVal, _ := s.caption(v.Caption)
		var geo tg.InputGeoPointClass = &tg.InputGeoPointEmpty{}
		if gp, ok := v.Geo.(*tg.GeoPoint); ok && gp != nil {
			igp := &tg.InputGeoPoint{Lat: gp.Lat, Long: gp.Long}
			if rad, hasRad := gp.GetAccuracyRadius(); hasRad {
				igp.SetAccuracyRadius(rad)
			}
			geo = igp
		}
		return &tg.InputPageBlockMap{
			Geo:     geo,
			Zoom:    v.Zoom,
			W:       v.W,
			H:       v.H,
			Caption: capVal,
		}, true
	case *tg.InputPageBlockMap:
		capVal, cCap := s.caption(v.Caption)
		if !cCap {
			return in, false
		}
		cp := *v
		cp.Caption = capVal
		return &cp, true
	case *tg.PageBlockButtonRow:
		var btns []tg.PageButton
		for i, btn := range v.Buttons {
			t, changed := s.text(btn.Text)
			if changed {
				if btns == nil {
					btns = slices.Clone(v.Buttons)
				}
				cpBtn := btn
				cpBtn.Text = t
				btns[i] = cpBtn
			}
		}
		if btns == nil {
			return in, false
		}
		cp := *v
		cp.Buttons = btns
		return &cp, true
	default:
		return in, false
	}
}

func (s *richInputSanitizer) text(in tg.RichTextClass) (tg.RichTextClass, bool) {
	if in == nil {
		return &tg.TextEmpty{}, true
	}
	switch v := in.(type) {
	case *tg.TextEmpty:
		return in, false
	case *tg.TextPlain:
		if v.Text == "" {
			return &tg.TextEmpty{}, true
		}
		return in, false
	// Server-detected auto-entity wrappers are rejected on InputRichMessage;
	// unwrap them to their inner RichText (matching TDLib get_input_rich_text).
	case *tg.TextMention:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextHashtag:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextCashtag:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextBotCommand:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextAutoURL:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextAutoEmail:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextAutoPhone:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextBankCard:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextTonAddress:
		s.hadAuto = true
		t, _ := s.text(v.Text)
		return t, true
	case *tg.TextConcat:
		var children []tg.RichTextClass
		for i, child := range v.Texts {
			nc, changed := s.text(child)
			if changed && children == nil {
				children = slices.Clone(v.Texts)
			}
			if children != nil {
				children[i] = nc
			}
		}
		if children == nil {
			return in, false
		}
		return &tg.TextConcat{Texts: children}, true
	case *tg.TextBold:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextBold{Text: t}, true
	case *tg.TextItalic:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextItalic{Text: t}, true
	case *tg.TextUnderline:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextUnderline{Text: t}, true
	case *tg.TextStrike:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextStrike{Text: t}, true
	case *tg.TextFixed:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextFixed{Text: t}, true
	case *tg.TextSubscript:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextSubscript{Text: t}, true
	case *tg.TextSuperscript:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextSuperscript{Text: t}, true
	case *tg.TextMarked:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextMarked{Text: t}, true
	case *tg.TextSpoiler:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextSpoiler{Text: t}, true
	case *tg.TextURL:
		t, changed := s.text(v.Text)
		if !changed && v.WebpageID == 0 {
			return in, false
		}
		return &tg.TextURL{Text: t, URL: v.URL, WebpageID: 0}, true
	case *tg.TextEmail:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextEmail{Text: t, Email: v.Email}, true
	case *tg.TextPhone:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextPhone{Text: t, Phone: v.Phone}, true
	case *tg.TextAnchor:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		return &tg.TextAnchor{Text: t, Name: v.Name}, true
	case *tg.TextDate:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	case *tg.TextMentionName:
		t, changed := s.text(v.Text)
		if s.resolveUser != nil {
			if _, known := s.seenUsers[v.UserID]; !known {
				if user, err := s.resolveUser(v.UserID); err == nil && user != nil {
					s.seenUsers[v.UserID] = user
					s.users = append(s.users, user)
				}
			}
			if s.seenUsers[v.UserID] == nil && s.stripUnresolvedMentions {
				return t, true
			}
		} else if s.stripUnresolvedMentions {
			return t, true
		}
		if !changed {
			return in, false
		}
		return &tg.TextMentionName{Text: t, UserID: v.UserID}, true
	case *tg.TextDiff:
		t1, c1 := s.text(v.Text)
		t2, c2 := s.text(v.OldText)
		if !c1 && !c2 {
			return in, false
		}
		return &tg.TextDiff{Text: t1, OldText: t2}, true
	case *tg.TextButton:
		t, changed := s.text(v.Text)
		if !changed {
			return in, false
		}
		cp := *v
		cp.Text = t
		return &cp, true
	default:
		return in, false
	}
}
