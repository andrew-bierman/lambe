package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// receipt names the durable record of one keyed request of this instance.
func (d *Daemon) receipt(kind, key string) (id, path string) {
	return receiptPath(d.opts.StateDir, InstanceLockName(d.opts.Config), kind, key)
}

// receiptPath is receipt for the instance that holds lockName.
func receiptPath(stateDir, lockName, kind, key string) (id, path string) {
	sum := sha256.Sum256([]byte(lockName + "\x00" + key))
	id = hex.EncodeToString(sum[:])
	return id, filepath.Join(stateDir, kind+"-receipt-"+id+".json")
}

// readReceipt decodes a saved receipt into record; found is false when there
// is none.
func readReceipt(path string, record any) (found bool, err error) {
	data, err := os.ReadFile(path) // #nosec G304 -- state directory and hex digest
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, record)
}

// writeReceipt replaces a receipt durably.
func writeReceipt(path string, record any) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	data, err := json.Marshal(record)
	if err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- daemon state directory
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}
