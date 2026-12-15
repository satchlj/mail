// Package push implements Android device registration, FCM HTTP v1 fanout,
// Web Push (VAPID/RFC 8291), and optional push-relay fanout.
package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/flock"
)

const pushLockTimeout = 60 * time.Second

// Registry stores FCM device tokens in an inter-process-safe JSON file.
type Registry struct {
	Config *config.Config
	Now    func() time.Time
}

type device struct {
	Token     string `json:"token"`
	Platform  string `json:"platform"`
	UpdatedAt int64  `json:"updated_at"`
}

type deviceFile struct {
	Devices []device `json:"devices"`
}

func (r Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func withRegistryLock(cfg *config.Config, fn func() error) error {
	return withFileLock(filepath.Join(cfg.StateDir, "push-devices.lock"), fn)
}

func withFileLock(path string, fn func() error) error {
	return withFileLockContext(context.Background(), path, fn)
}

func withFileLockContext(ctx context.Context, path string, fn func() error) error {
	lock, acquired, err := flock.WaitExclusiveContext(ctx, path, pushLockTimeout, 25*time.Millisecond)
	if err != nil {
		return fmt.Errorf("lock %s: %w", filepath.Base(path), err)
	}
	if !acquired {
		return fmt.Errorf("lock %s timed out after %s", filepath.Base(path), pushLockTimeout)
	}
	defer lock.Close()
	return fn()
}

func readDevices(path string) deviceFile {
	raw := rawDevices(path)
	data := deviceFile{Devices: make([]device, 0, len(raw))}
	for _, record := range raw {
		var item device
		var object map[string]any
		if json.Unmarshal(record, &object) == nil && object != nil && json.Unmarshal(record, &item) == nil {
			data.Devices = append(data.Devices, item)
		}
	}
	return data
}

// Register inserts or refreshes one token, preserving the Python registry order.
func (r Registry) Register(token, platform string) error {
	if r.Config == nil {
		return errors.New("push registry config is required")
	}
	return withRegistryLock(r.Config, func() error {
		raw := rawDevices(r.Config.PushDevicesFile())
		kept := make([]json.RawMessage, 0, len(raw)+1)
		updated := map[string]any{}
		for _, record := range raw {
			var item map[string]any
			if json.Unmarshal(record, &item) == nil && item != nil {
				if existingToken, ok := item["token"].(string); ok && existingToken == token {
					for key, value := range item {
						updated[key] = value
					}
					continue
				}
			}
			kept = append(kept, record)
		}
		updated["token"] = token
		updated["platform"] = platform
		updated["updated_at"] = r.now().Unix()
		record, err := json.Marshal(updated)
		if err != nil {
			return err
		}
		kept = append(kept, record)
		return atomicfile.WriteJSON(r.Config.PushDevicesFile(), struct {
			Devices []json.RawMessage `json:"devices"`
		}{kept}, 0o600)
	})
}

func rawDevices(path string) []json.RawMessage {
	var data struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if found, err := atomicfile.ReadJSON(path, &data); err != nil || !found || data.Devices == nil {
		return []json.RawMessage{}
	}
	return data.Devices
}

func (r Registry) tokens() []string {
	raw := rawDevices(r.Config.PushDevicesFile())
	tokens := make([]string, 0, len(raw))
	for _, record := range raw {
		var item device
		if json.Unmarshal(record, &item) == nil && item.Platform == "android" && item.Token != "" {
			tokens = append(tokens, item.Token)
		}
	}
	return tokens
}

func (r Registry) removeTokens(stale map[string]bool) error {
	if len(stale) == 0 {
		return nil
	}
	return withRegistryLock(r.Config, func() error {
		raw := rawDevices(r.Config.PushDevicesFile())
		kept := make([]json.RawMessage, 0, len(raw))
		for _, record := range raw {
			var item map[string]any
			if json.Unmarshal(record, &item) == nil {
				if token, ok := item["token"].(string); ok && stale[token] {
					continue
				}
			}
			kept = append(kept, record)
		}
		return atomicfile.WriteJSON(r.Config.PushDevicesFile(), struct {
			Devices []json.RawMessage `json:"devices"`
		}{kept}, 0o600)
	})
}
