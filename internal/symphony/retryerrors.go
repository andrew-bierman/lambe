// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

// ScanRetryErrors returns, by issue id, why each pending retry in dir was
// scheduled. It is for status output, so unreadable checkpoints are skipped.
func ScanRetryErrors(dir string) map[string]string {
	out := map[string]string{}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, path := range paths {
		file, err := os.Open(path) // #nosec G304 -- private checkpoint directory
		if err != nil {
			continue
		}
		var saved checkpoint
		err = json.NewDecoder(io.LimitReader(file, maxCheckpointBytes)).Decode(&saved)
		_ = file.Close()
		if err == nil && saved.Retry != nil && saved.Retry.Error != "" {
			out[saved.Issue.ID] = saved.Retry.Error
		}
	}
	return out
}
