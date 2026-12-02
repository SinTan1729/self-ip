// SPDX-FileCopyrightText: 2026 Sayantan Santra <sayantan.santra689@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package internal

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	logInsert uint8 = iota
	logEdit
	logDelete

	maxBanLogEntrySize = 64 << 20
	banLogCompactRatio = 5
)

func InitBanManager() (*BanManager, error) {
	b := &BanManager{
		records:    make(map[netip.Addr]*banRecord),
		path:       "./state/banManager.gob",
		Threshold:  5,
		BaseDelay:  30 * time.Second,
		Multiplier: 2,
		MaxDelay:   7 * 24 * time.Hour,
		ResetAfter: 24 * time.Hour,
	}

	b.diskMu.Lock()
	defer b.diskMu.Unlock()

	if err := b.Pull(); err != nil {
		return nil, err
	}
	if err := b.Compact(); err != nil {
		return nil, err
	}

	return b, nil
}

func (m *BanManager) Push(entry banLogEntry) error {
	if entry.IP == "" {
		return errors.New("Ban log entry has an empty IP")
	}
	if _, err := netip.ParseAddr(entry.IP); err != nil {
		return fmt.Errorf("Invalid IP in ban log entry %q: %w", entry.IP, err)
	}
	switch entry.Type {
	case logInsert, logEdit:
		if entry.Record == nil {
			return errors.New("Insert/edit ban log entry has no record")
		}
	case logDelete:
		if entry.Record != nil {
			return errors.New("Delete ban log entry unexpectedly has a record")
		}
	default:
		return fmt.Errorf("Unknown ban log entry type %d", entry.Type)
	}

	var payload bytes.Buffer
	if err := gob.NewEncoder(&payload).Encode(entry); err != nil {
		return fmt.Errorf("Encode ban log entry: %w", err)
	}
	if payload.Len() == 0 || payload.Len() > maxBanLogEntrySize {
		return fmt.Errorf("Ban log entry size %d is outside the permitted range", payload.Len())
	}

	frame := make([]byte, 4+payload.Len()+4)
	binary.BigEndian.PutUint32(frame[:4], uint32(payload.Len()))
	copy(frame[4:], payload.Bytes())
	binary.BigEndian.PutUint32(frame[4+payload.Len():], crc32.ChecksumIEEE(payload.Bytes()))

	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("Create ban log directory: %w", err)
	}

	f, err := os.OpenFile(m.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("Open ban log for append: %w", err)
	}

	remaining := frame
	for len(remaining) > 0 {
		n, writeErr := f.Write(remaining)
		remaining = remaining[n:]
		if writeErr != nil {
			_ = f.Close()
			return fmt.Errorf("Append ban log entry: %w", writeErr)
		}
		if n == 0 {
			_ = f.Close()
			return fmt.Errorf("Append ban log entry: %w", io.ErrShortWrite)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("Sync ban log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("Close ban log: %w", err)
	}

	m.logFrames += 1
	return nil
}

func (m *BanManager) Pull() error {
	f, err := os.Open(m.path)
	if errors.Is(err, os.ErrNotExist) {
		m.mu.Lock()
		m.records = make(map[netip.Addr]*banRecord)
		m.logFrames = 0
		m.mu.Unlock()
		return nil
	}
	if err != nil {
		return fmt.Errorf("Open ban log: %w", err)
	}
	defer f.Close()

	loaded := make(map[netip.Addr]*banRecord)
	var header [4]byte
	var offset int64
	var frameCount = 0

	for {
		n, readErr := io.ReadFull(f, header[:])
		if readErr == io.EOF && n == 0 {
			break
		}
		if readErr == io.ErrUnexpectedEOF || (readErr == io.EOF && n != 0) {
			// An incomplete trailing header is discarded by startup compaction.
			break
		}
		if readErr != nil {
			return fmt.Errorf("Read ban log header at offset %d: %w", offset, readErr)
		}
		frameOffset := offset
		offset += int64(len(header))

		length := binary.BigEndian.Uint32(header[:])
		if length == 0 || length > maxBanLogEntrySize {
			return fmt.Errorf("Invalid ban log frame length %d at offset %d", length, frameOffset)
		}

		payload := make([]byte, int(length))
		if _, readErr := io.ReadFull(f, payload); readErr != nil {
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				break
			}
			return fmt.Errorf("Read ban log payload at offset %d: %w", offset, readErr)
		}
		offset += int64(length)

		var checksum [4]byte
		if _, readErr := io.ReadFull(f, checksum[:]); readErr != nil {
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				break
			}
			return fmt.Errorf("Read ban log checksum at offset %d: %w", offset, readErr)
		}
		offset += int64(len(checksum))

		if got, want := crc32.ChecksumIEEE(payload), binary.BigEndian.Uint32(checksum[:]); got != want {
			return fmt.Errorf("Ban log checksum mismatch at offset %d", frameOffset)
		}

		var entry banLogEntry
		if err := gob.NewDecoder(bytes.NewReader(payload)).Decode(&entry); err != nil {
			return fmt.Errorf("Decode ban log entry at offset %d: %w", frameOffset, err)
		}

		addr, parseErr := netip.ParseAddr(entry.IP)
		if parseErr != nil || entry.IP == "" {
			return fmt.Errorf("Invalid IP %q in ban log entry at offset %d", entry.IP, frameOffset)
		}
		addr = addr.Unmap()

		frameCount += 1
		switch entry.Type {
		case logInsert:
			if entry.Record == nil {
				return fmt.Errorf("Insert for %s has no record at offset %d", entry.IP, frameOffset)
			}
			if _, exists := loaded[addr]; exists {
				return fmt.Errorf("Duplicate insert for %s at offset %d", entry.IP, frameOffset)
			}
			copy := *entry.Record
			loaded[addr] = &copy

		case logEdit:
			if entry.Record == nil {
				return fmt.Errorf("Edit for %s has no record at offset %d", entry.IP, frameOffset)
			}
			if _, exists := loaded[addr]; !exists {
				return fmt.Errorf("Edit for unknown IP %s at offset %d", entry.IP, frameOffset)
			}
			copy := *entry.Record
			loaded[addr] = &copy

		case logDelete:
			if entry.Record != nil {
				return fmt.Errorf("Delete for %s unexpectedly has a record at offset %d", entry.IP, frameOffset)
			}
			if _, exists := loaded[addr]; !exists {
				return fmt.Errorf("Delete for unknown IP %s at offset %d", entry.IP, frameOffset)
			}
			delete(loaded, addr)

		default:
			return fmt.Errorf("Unknown ban log entry type %d at offset %d", entry.Type, frameOffset)
		}
	}

	m.logFrames = frameCount
	m.mu.Lock()
	m.records = loaded
	m.mu.Unlock()
	return nil
}

func (m *BanManager) Compact() error {
	m.mu.RLock()
	records := make(map[string]banRecord, len(m.records))
	for addr, record := range m.records {
		if record != nil {
			records[addr.String()] = *record
		}
	}
	m.mu.RUnlock()

	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("Create ban log directory: %w", err)
	}
	f, err := os.CreateTemp(dir, filepath.Base(m.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("Create temporary ban log: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	writeEntry := func(entry banLogEntry) error {
		var payload bytes.Buffer
		if err := gob.NewEncoder(&payload).Encode(entry); err != nil {
			return fmt.Errorf("Encode compacted entry: %w", err)
		}
		if payload.Len() == 0 || payload.Len() > maxBanLogEntrySize {
			return fmt.Errorf("Compacted entry size %d is outside the permitted range", payload.Len())
		}
		frame := make([]byte, 4+payload.Len()+4)
		binary.BigEndian.PutUint32(frame[:4], uint32(payload.Len()))
		copy(frame[4:], payload.Bytes())
		binary.BigEndian.PutUint32(frame[4+payload.Len():], crc32.ChecksumIEEE(payload.Bytes()))
		for len(frame) > 0 {
			n, writeErr := f.Write(frame)
			frame = frame[n:]
			if writeErr != nil {
				return writeErr
			}
			if n == 0 {
				return io.ErrShortWrite
			}
		}
		return nil
	}

	// Sort keys to make compacted output deterministic.
	ips := make([]string, 0, len(records))
	for ip := range records {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	for _, ip := range ips {
		record := records[ip]
		if err := writeEntry(banLogEntry{Type: logInsert, IP: ip, Record: &record}); err != nil {
			_ = f.Close()
			return fmt.Errorf("Write compacted ban log: %w", err)
		}
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("Sync compacted ban log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("Close compacted ban log: %w", err)
	}
	if err := os.Rename(tmp, m.path); err != nil {
		return fmt.Errorf("Replace ban log with compacted log: %w", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("Open ban log directory for sync: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("Sync ban log directory: %w", err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("Close ban log directory: %w", err)
	}

	m.logDirty = false
	m.logFrames = len(records)
	return nil
}

func (m *BanManager) IsBanned(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}

	addr = addr.Unmap()

	m.mu.RLock()
	defer m.mu.RUnlock()

	record, ok := m.records[addr]
	return ok && time.Now().Before(record.BannedUntil)
}

func (m *BanManager) ProcessBan(ip string) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		log.Printf(Red+"Invalid IP address: %v"+Reset, err)
		return
	}
	ipAddr := addr.Unmap()

	if m.Threshold == 0 || m.Multiplier == 0 ||
		m.BaseDelay <= 0 || m.MaxDelay <= 0 {
		log.Println(Red + "Invalid ban manager configuration" + Reset)
		return
	}

	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	// A previous failed append may have left an incomplete tail. Repair the
	// file from the in-memory state before appending another event.
	canPush := true
	if m.logDirty {
		if err := m.Compact(); err != nil {
			log.Printf(Red+"Failed to repair ban log before append: %v"+Reset, err)
			canPush = false
		}
	}

	m.mu.RLock()
	var next banRecord
	_, exists := m.records[ipAddr]
	if current := m.records[ipAddr]; current != nil {
		next = *current
	}
	m.mu.RUnlock()

	now := time.Now()
	wasBanned := now.Before(next.BannedUntil)
	previousBanUntil := next.BannedUntil

	// Reset escalation after inactivity.
	if !next.LastFailed.IsZero() &&
		m.ResetAfter > 0 &&
		now.Sub(next.LastFailed) > m.ResetAfter {
		next.Failures = 0
		next.BanLevel = 0
		next.BannedUntil = time.Time{}
		wasBanned = false
	}

	next.LastFailed = now
	next.Failures++

	banned := false
	var duration time.Duration
	if next.Failures >= m.Threshold {
		next.Failures -= m.Threshold

		if next.BanLevel < ^uint32(0) {
			next.BanLevel++
		}

		duration = m.BaseDelay
		for i := uint32(1); i < next.BanLevel; i++ {
			if duration >= m.MaxDelay/time.Duration(m.Multiplier) {
				duration = m.MaxDelay
				break
			}
			duration *= time.Duration(m.Multiplier)
		}
		if duration > m.MaxDelay {
			duration = m.MaxDelay
		}
		next.BannedUntil = now.Add(duration)
		banned = true
	}

	if canPush {
		entryType := logInsert
		if exists {
			entryType = logEdit
		}
		entry := banLogEntry{Type: entryType, IP: ipAddr.String(), Record: &next}
		if err := m.Push(entry); err != nil {
			log.Printf(Red+"Failed to persist ban record: %v"+Reset, err)
			m.logDirty = true
		}
	}

	m.mu.Lock()
	m.records[ipAddr] = &next
	m.mu.Unlock()

	if banned {
		if wasBanned {
			log.Printf(
				"IP ban extended: ip=%s level=%d duration=%s previous_expiry=%s new_expiry=%s",
				ip,
				next.BanLevel,
				duration,
				previousBanUntil.Format(time.RFC3339),
				next.BannedUntil.Format(time.RFC3339),
			)
		} else {
			log.Printf(
				"IP banned: ip=%s level=%d duration=%s expires=%s",
				ip,
				next.BanLevel,
				duration,
				next.BannedUntil.Format(time.RFC3339),
			)
		}
	}

	if m.logDirty || len(m.records)*banLogCompactRatio < m.logFrames {
		if err := m.Compact(); err != nil {
			log.Printf(Red+"Failed to compact ban log: %v"+Reset, err)
			m.logDirty = true
		}
	}
}

func (m *BanManager) Reset(ip string) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		log.Printf(Red+"Invalid IP address: %v"+Reset, err)
		return
	}

	addr = addr.Unmap()

	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	canPush := true
	if m.logDirty {
		if err := m.Compact(); err != nil {
			log.Printf(Red+"Failed to repair ban log before append: %v"+Reset, err)
			canPush = false
		}
	}

	m.mu.RLock()
	record := m.records[addr]
	if record == nil {
		m.mu.RUnlock()
		return
	}
	previous := *record
	m.mu.RUnlock()

	if canPush {
		if err := m.Push(banLogEntry{Type: logDelete, IP: addr.String()}); err != nil {
			log.Printf(Red+"Failed to persist ban reset: %v"+Reset, err)
			m.logDirty = true
		}
	}

	m.mu.Lock()
	delete(m.records, addr)
	m.mu.Unlock()

	log.Printf(
		"IP ban record reset after successful authentication: ip=%s previous_level=%d previous_failures=%d",
		addr,
		previous.BanLevel,
		previous.Failures,
	)

	if m.logDirty || len(m.records)*banLogCompactRatio < m.logFrames {
		if err := m.Compact(); err != nil {
			log.Printf(Red+"Failed to compact ban log: %v"+Reset, err)
			m.logDirty = true
		}
	}
}
