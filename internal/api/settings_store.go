// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Load and save for the JSON settings blobs in app_settings, and the in-memory cache every settings family shares

package api

import (
	"database/sql"
	"encoding/json"
	"sync"
)

// Missing rows yield the defaults with no error
func loadAppSetting[T any](db *sql.DB, key string, defaults T) (T, error) {
	var value []byte
	err := db.QueryRow(`SELECT value FROM app_settings WHERE key = $1`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return defaults, nil
	}
	if err != nil {
		var zero T
		return zero, err
	}
	var settings T
	if err := json.Unmarshal(value, &settings); err != nil {
		var zero T
		return zero, err
	}
	return settings, nil
}

func saveAppSetting[T any](db *sql.DB, key string, value T) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
		INSERT INTO app_settings (key, value, updated_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = CURRENT_TIMESTAMP
	`, key, payload)
	return err
}

// Read once on first use, and every successful persist refreshes the copy
type settingCache[T any] struct {
	mu     sync.RWMutex
	loaded bool
	value  T
}

func (c *settingCache[T]) get() (T, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.value, c.loaded
}

func (c *settingCache[T]) set(value T) {
	c.mu.Lock()
	c.value = value
	c.loaded = true
	c.mu.Unlock()
}

// Seal and open keep secrets encrypted in the row and plain in the cache
type appSetting[T any] struct {
	key       string
	defaults  func() T
	normalize func(T) T
	seal      func(T) (T, error)
	open      func(T) T
}

func (a appSetting[T]) load(db *sql.DB) (T, error) {
	value, err := loadAppSetting(db, a.key, a.defaults())
	if err == nil && a.open != nil {
		value = a.open(value)
	}
	return value, err
}

func (a appSetting[T]) sealed(value T) (T, error) {
	if a.seal == nil {
		return value, nil
	}
	return a.seal(value)
}

// Failed loads read as the defaults and are retried on the next call
func (a appSetting[T]) get(db *sql.DB, cache *settingCache[T]) T {
	value, err := cachedAppSetting(cache, func() (T, error) { return a.load(db) })
	if err != nil {
		value = a.defaults()
	}
	return a.normalize(value)
}

func (a appSetting[T]) put(db *sql.DB, cache *settingCache[T], value T) error {
	value = a.normalize(value)
	stored, err := a.sealed(value)
	if err != nil {
		return err
	}
	if err := saveAppSetting(db, a.key, stored); err != nil {
		return err
	}
	cache.set(value)
	return nil
}

// Writes the row only on first boot, so a row another node stored first is what the cache ends up holding
func (a appSetting[T]) seed(db *sql.DB, cache *settingCache[T], value T) error {
	stored, err := a.sealed(a.normalize(value))
	if err != nil {
		return err
	}
	payload, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if _, err := db.Exec(`INSERT INTO app_settings (key, value, updated_at) VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO NOTHING`, a.key, payload); err != nil {
		return err
	}
	loaded, err := a.load(db)
	if err != nil {
		return err
	}
	cache.set(loaded)
	return nil
}

// Starts from the stored value, so a field the request leaves out keeps it and only an explicit empty value clears one
func patchSetting[T any](current T, body []byte) (T, error) {
	var payload T
	copied, err := json.Marshal(current)
	if err != nil {
		return payload, err
	}
	// The cached value shares its slices and maps, which decoding into it would overwrite in place
	if err := json.Unmarshal(copied, &payload); err != nil {
		return payload, err
	}
	err = json.Unmarshal(body, &payload)
	return payload, err
}

// Load errors are returned uncached so the next call retries
func cachedAppSetting[T any](cache *settingCache[T], load func() (T, error)) (T, error) {
	if value, ok := cache.get(); ok {
		return value, nil
	}
	value, err := load()
	if err != nil {
		var zero T
		return zero, err
	}
	cache.set(value)
	return value, nil
}
