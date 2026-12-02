// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/filelock"
)

type DeploymentEnvironmentMigration struct {
	Fingerprint string   `json:"plan_sha256"`
	Keys        []string `json:"keys"`
	Backup      string   `json:"backup,omitempty"`
}

// MigrateDeploymentEnvironmentFile retires the imported assignments after an
// operator has checked their digest and verified the new build. The active
// document must contain the same values, including explicitly empty entries.
func (c *Config) MigrateDeploymentEnvironmentFile(ctx context.Context, confirmation string) (DeploymentEnvironmentMigration, error) {
	var plan DeploymentEnvironmentMigration
	binding := c.deploymentEnvironment()
	if binding == nil || c.envPath == "" {
		return plan, ErrDeploymentEnvironmentUnavailable
	}
	if confirmation != "check" {
		lock, err := filelock.Acquire(ctx, c.envPath+".lock")
		if err != nil {
			return plan, err
		}
		defer lock.Close()
	}
	fi, err := os.Lstat(c.envPath)
	if err != nil {
		return plan, err
	}
	if !fi.Mode().IsRegular() {
		return plan, errors.New("deployment environment file must be a regular file")
	}
	data, err := os.ReadFile(c.envPath)
	if err != nil {
		return plan, err
	}
	version, record, err := binding.read(ctx)
	if err != nil {
		return plan, err
	}
	imported := make(map[string]string)
	for key, value := range ParseDotEnv(string(data)) {
		if _, managed := deploymentFields[key]; !managed {
			continue
		}
		active, found := record.Active[key]
		if (!found || active != value) && record.RetiredAI[key] != deploymentAssignmentDigest(key, value) {
			return plan, fmt.Errorf("%s differs from its active database setting", key)
		}
		imported[key] = value
	}
	plan.Keys = slices.Sorted(maps.Keys(imported))
	digest := sha256.New()
	_, _ = digest.Write(data)
	_, _ = digest.Write([]byte("\x00" + strconv.FormatInt(version, 10)))
	plan.Fingerprint = hex.EncodeToString(digest.Sum(nil))
	if confirmation == "check" {
		return plan, nil
	}
	if confirmation != plan.Fingerprint {
		return plan, errors.New("deployment environment changed after it was checked")
	}
	if len(imported) == 0 {
		return plan, nil
	}
	var remaining strings.Builder
	for _, line := range strings.SplitAfter(string(data), "\n") {
		keep := true
		for key := range ParseDotEnv(line) {
			_, remove := imported[key]
			keep = !remove
		}
		if keep {
			remaining.WriteString(line)
		}
	}
	file, err := os.CreateTemp(filepath.Dir(c.envPath), ".env.before-database-*")
	if err != nil {
		return plan, err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return plan, err
	}
	plan.Backup = file.Name()
	current, err := os.Lstat(c.envPath)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, fi) {
		return plan, errors.New("deployment environment file changed while writing its backup")
	}
	latest, err := os.ReadFile(c.envPath)
	if err != nil || !bytes.Equal(latest, data) {
		return plan, errors.New("deployment environment changed while writing its backup")
	}
	if err := atomicWriteFile(c.envPath, []byte(remaining.String()), fi.Mode().Perm()); err != nil {
		return plan, err
	}
	return plan, nil
}
