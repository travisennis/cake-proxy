package capture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ReadExchangeFile reads one persisted exchange record without creating
// directories, pruning, or modifying files. It applies the same decoding rules
// as the store: an empty id falls back to the file name and an in-flight start
// record is read as interrupted in memory.
func ReadExchangeFile(path string) (Exchange, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Exchange{}, fmt.Errorf("read exchange %s: %w", path, err)
	}
	record, err := decodeExchange(path, data)
	if err != nil {
		return Exchange{}, err
	}
	return record, nil
}

// ReadExchangeDir reads every .json exchange record file in dir without
// creating, pruning, or modifying anything. Files that cannot be read or
// decoded are skipped. A missing directory returns no records and no error.
func ReadExchangeDir(dir string) ([]Exchange, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read exchange directory %s: %w", dir, err)
	}
	records := make([]Exchange, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		record, err := ReadExchangeFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		records = append(records, record)
	}
	return records, nil
}

func decodeExchange(path string, data []byte) (Exchange, error) {
	var record Exchange
	if err := json.Unmarshal(data, &record); err != nil {
		return Exchange{}, fmt.Errorf("parse exchange %s: %w", path, err)
	}
	if record.ID == "" {
		record.ID = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	if record.State == StateInFlight {
		record.State = StateInterrupted
	}
	return record, nil
}
