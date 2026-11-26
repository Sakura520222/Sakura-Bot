// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/gotd/td/crypto/srp"
	"golang.org/x/term"
)

const usage = "sakura-worker edge <pair|status|login|allow|deny|run|rotate|unlink|forget> [--state file] [--passphrase-file file]"

func masked(ctx context.Context, prompt string) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("an interactive terminal is required for this secret")
	}
	old, e := term.GetState(fd)
	if e != nil {
		return nil, e
	}
	fmt.Fprint(os.Stderr, prompt+": ")
	defer fmt.Fprintln(os.Stderr)
	type result struct {
		b []byte
		e error
	}
	out := make(chan result)
	go func() {
		b, e := term.ReadPassword(fd)
		select {
		case out <- result{b, e}:
		case <-ctx.Done():
			clear(b)
		}
	}()
	select {
	case r := <-out:
		return r.b, r.e
	case <-ctx.Done():
		_ = term.Restore(fd, old)
		return nil, ctx.Err()
	}
}
func passphrase(ctx context.Context, path string) ([]byte, error) {
	if path == "" {
		return masked(ctx, "Local encrypted state passphrase")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, errors.New("cannot open local passphrase file")
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 4097))
	if e != nil || len(b) > 4096 {
		return nil, errors.New("invalid local passphrase file")
	}
	return bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r")), nil
}
func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
func terminalQR(ctx context.Context, data []byte) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		return errors.New("QR login requires an interactive terminal")
	}
	img, e := png.Decode(bytes.NewReader(data))
	if e != nil {
		return errors.New("invalid local QR image")
	}
	width := img.Bounds().Dx()
	if width != img.Bounds().Dy() || width > 2048 {
		return errors.New("invalid QR dimensions")
	}
	dark := func(x, y int) bool { r, _, _, _ := img.At(x, y).RGBA(); return r < 32768 }
	unit := width
	for y := 0; y < width; y++ {
		last := dark(0, y)
		run := 0
		for x := 0; x < width; x++ {
			next := dark(x, y)
			if next != last {
				unit = gcd(unit, run)
				run = 0
				last = next
			}
			run++
		}
		unit = gcd(unit, run)
	}
	if unit < 1 || width/unit > 180 {
		return errors.New("cannot render QR modules")
	}
	fmt.Fprintln(os.Stderr, "Scan only your own request in Telegram Settings → Devices → Link Desktop Device.")
	for y := 0; y < width; y += unit * 2 {
		var row strings.Builder
		row.WriteString("\x1b[30;47m")
		for x := 0; x < width; x += unit {
			top := dark(x, y)
			bottom := y+unit < width && dark(x, y+unit)
			switch {
			case top && bottom:
				row.WriteRune('█')
			case top:
				row.WriteRune('▀')
			case bottom:
				row.WriteRune('▄')
			default:
				row.WriteByte(' ')
			}
		}
		row.WriteString("\x1b[0m")
		fmt.Fprintln(os.Stderr, row.String())
	}
	return nil
}
func localProof(ctx context.Context, p userbotpool.SRPParameters) (userbotpool.Proof, error) {
	b, e := masked(ctx, "Telegram two-step verification password (local only)")
	if e != nil {
		return userbotpool.Proof{}, e
	}
	defer clear(b)
	var random [256]byte
	if _, e = rand.Read(random[:]); e != nil {
		return userbotpool.Proof{}, e
	}
	defer clear(random[:])
	a, e := srp.NewSRP(rand.Reader).Hash(b, p.B, random[:], srp.Input{Salt1: p.Salt1, Salt2: p.Salt2, G: p.G, P: p.P})
	return userbotpool.Proof{A: a.A, M1: a.M1}, e
}

func Command(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Println(usage)
		return nil
	}
	op := args[0]
	switch op {
	case "pair", "status", "login", "allow", "deny", "run", "rotate", "unlink", "forget":
	default:
		return errors.New(usage)
	}
	base, e := os.UserConfigDir()
	if e != nil {
		return e
	}
	f := flag.NewFlagSet("edge "+op, flag.ContinueOnError)
	state := f.String("state", filepath.Join(base, "Sakura-Bot", "edge.enc"), "encrypted local state file")
	passFile := f.String("passphrase-file", "", "local passphrase file for unattended operation")
	origin := f.String("origin", "", "console HTTPS origin (pair only)")
	device := f.String("device", "", "console device ID (pair only)")
	chat := f.Int64("channel", 0, "locally permitted signed Telegram channel ID")
	days := f.Int("days", 30, "maximum locally approved history look-back, in days")
	private := f.Bool("private-invite", false, "read the selected private channel's invitation from the terminal")
	once := f.Bool("once", false, "poll and process at most one bounded page")
	if e = f.Parse(args[1:]); errors.Is(e, flag.ErrHelp) {
		return nil
	} else if e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New(usage)
	}
	pwd, e := passphrase(ctx, *passFile)
	if e != nil {
		return e
	}
	v, e := OpenVault(ctx, *state, pwd, op == "pair")
	clear(pwd)
	if e != nil {
		return e
	}
	defer v.Close()
	if op == "forget" {
		return v.Forget()
	}
	p := &v.Profile
	if op == "pair" {
		w, e := NewWire(*origin, *device, nil)
		if e != nil {
			return e
		}
		code, e := masked(ctx, "One-time console pairing code")
		if e != nil {
			return e
		}
		defer clear(code)
		i, e := w.Pair(ctx, v, strings.TrimSpace(string(code)))
		if e != nil {
			return e
		}
		fmt.Printf("Device %s · %s\nConfirm the public key fingerprint in the console:\n%s\n", i.Device, i.State, edgerelay.Hash(p.Key.Public().(ed25519.PublicKey)))
		return nil
	}
	w, e := NewWire(p.Origin, p.Device, nil)
	if e != nil {
		return e
	}
	a := Agent{Wire: w, Vault: v}
	switch op {
	case "allow":
		var code []byte
		if *private {
			code, e = masked(ctx, "Private invitation for this channel (kept on this device)")
			if e != nil {
				return e
			}
			defer clear(code)
		}
		return a.Allow(*chat, *days, string(code))
	case "deny":
		delete(p.Allowed, *chat)
		return v.Save()
	case "rotate":
		if e := w.Rotate(ctx, v); e != nil {
			return e
		}
		fmt.Println("New public key fingerprint:", edgerelay.Hash(p.Key.Public().(ed25519.PublicKey)))
		return nil
	case "status":
		if e = w.recoverKey(ctx, v); e != nil {
			return e
		}
		i, e := w.hello(ctx, p.Key, p.Generation)
		if e != nil {
			return e
		}
		fmt.Printf("Device %s · %s · key generation %d\nFingerprint %s\nLocal Telegram session present: %t\n", i.Device, i.State, i.Generation, edgerelay.Hash(p.Key.Public().(ed25519.PublicKey)), len(p.Session) > 0)
		for id, v := range p.Allowed {
			fmt.Printf("Approved channel %d · %d days\n", id, v.MaxDays)
		}
		return nil
	}
	if op == "unlink" && len(p.Session) == 0 {
		return a.Unlink(ctx)
	}
	cfg := config.Default()
	appID, e := cfg.TelegramAPIID()
	if e != nil || appID < 1 || cfg.TelegramAPIHash() == "" {
		return errors.New("set TELEGRAM_API_ID and TELEGRAM_API_HASH on this device")
	}
	a.Telegram = userbotpool.Telegram{AppID: appID, AppHash: cfg.TelegramAPIHash()}
	switch op {
	case "login":
		return a.Login(ctx, userbotpool.Dialog{ShowQR: func(c context.Context, b []byte, _ time.Time) error { return terminalQR(c, b) }, SRP: localProof})
	case "run":
		return a.Run(ctx, *once)
	case "unlink":
		return a.Unlink(ctx)
	}
	return errors.New(usage)
}
