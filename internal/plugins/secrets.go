// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin passwords and stored values, sealed at rest under the server secret

package plugins

import (
	"encoding/json"
	"log"
	"maps"
	"strings"

	"github.com/getmatinee/matinee-server/internal/secret"
)

const sealedPrefix = "sealed:"

// The size a stored value had before it was sealed, where 28 bytes are the nonce and the tag around it
const plainLengthSQL = `CASE WHEN SUBSTR(value, 1, 7) = 'sealed:' THEN (LENGTH(value) - 7) * 3 / 4 - 28 ELSE LENGTH(value) END`

func (m *Manager) seal(plain string) (string, error) {
	sealed, err := secret.Seal(plain, m.deps.Secret)
	if err != nil || sealed == "" {
		return "", err
	}
	return sealedPrefix + sealed, nil
}

// Values without the prefix are plain text. False means the value was sealed under another server secret
func (m *Manager) open(stored string) (string, bool) {
	sealed, ok := strings.CutPrefix(stored, sealedPrefix)
	if !ok {
		return stored, true
	}
	plain, err := secret.Open(sealed, m.deps.Secret)
	return plain, err == nil
}

// Copy of config with every password replaced, the ones inside list entries too. An empty replacement drops the key
func ReplacePasswords(fields []ConfigField, config map[string]any, replace func(value string) string) map[string]any {
	out := make(map[string]any, len(config))
	maps.Copy(out, config)
	for _, field := range fields {
		switch field.Type {
		case "password":
			value, ok := out[field.Key].(string)
			if !ok || value == "" {
				continue
			}
			if replaced := replace(value); replaced != "" {
				out[field.Key] = replaced
			} else {
				delete(out, field.Key)
			}
		case "list":
			entries, ok := out[field.Key].([]any)
			if !ok {
				continue
			}
			copied := make([]any, len(entries))
			for n, entry := range entries {
				copied[n] = entry
				if values, ok := entry.(map[string]any); ok {
					copied[n] = ReplacePasswords(field.Fields, values, replace)
				}
			}
			out[field.Key] = copied
		}
	}
	return out
}

// Passwords that cannot be opened are left out, so the plugin and its settings see them as not set
func (m *Manager) OpenConfig(fields []ConfigField, stored []byte) map[string]any {
	config := map[string]any{}
	if len(stored) > 0 {
		_ = json.Unmarshal(stored, &config)
	}
	return ReplacePasswords(fields, config, func(value string) string {
		plain, _ := m.open(value)
		return plain
	})
}

func (m *Manager) SealConfig(fields []ConfigField, config map[string]any) (string, error) {
	var failed error
	sealed := ReplacePasswords(fields, config, func(value string) string {
		out, err := m.seal(value)
		if err != nil {
			failed = err
		}
		return out
	})
	if failed != nil {
		return "", failed
	}
	raw, err := json.Marshal(sealed)
	return string(raw), err
}

// Seals what the database still holds in plain text, since rows can be edited or restored outside Matinee
func (m *Manager) sealStored(pluginID string, fields []ConfigField, config []byte) {
	plain := false
	stored := map[string]any{}
	_ = json.Unmarshal(config, &stored)
	ReplacePasswords(fields, stored, func(value string) string {
		plain = plain || !strings.HasPrefix(value, sealedPrefix)
		return value
	})
	if plain {
		sealed, err := m.SealConfig(fields, stored)
		if err == nil {
			_, err = m.deps.DB.Exec(`UPDATE plugins SET config = $1 WHERE plugin_id = $2`, sealed, pluginID)
		}
		if err != nil {
			log.Printf("plugins: could not encrypt the passwords of %s: %v", pluginID, err)
		}
	}
	if err := m.sealStorage(pluginID); err != nil {
		log.Printf("plugins: could not encrypt the stored values of %s: %v", pluginID, err)
	}
}

func (m *Manager) sealStorage(pluginID string) error {
	rows, err := m.deps.DB.Query(`
		SELECT key, value FROM plugin_storage
		WHERE plugin_id = $1 AND value <> '' AND SUBSTR(value, 1, 7) <> 'sealed:'
	`, pluginID)
	if err != nil {
		return err
	}
	defer rows.Close()
	plain := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		plain[key] = value
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for key, value := range plain {
		sealed, err := m.seal(value)
		if err != nil {
			return err
		}
		if _, err := m.deps.DB.Exec(`UPDATE plugin_storage SET value = $1 WHERE plugin_id = $2 AND key = $3`, sealed, pluginID, key); err != nil {
			return err
		}
	}
	return nil
}
