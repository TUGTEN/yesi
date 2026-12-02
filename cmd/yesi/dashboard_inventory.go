package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

const (
	dashboardConfigLimit = 16 << 10
	dashboardMaxApps     = 32
)

var errDashboardInventory = errors.New("invalid dashboard inventory")

type dashboardTarget struct {
	App    string `json:"app"`
	Socket string `json:"socket"`
}

func readDashboardInventory(path string) ([]dashboardTarget, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > dashboardConfigLimit {
		return nil, errDashboardInventory
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if after, err := file.Stat(); err != nil || !os.SameFile(info, after) {
		return nil, errDashboardInventory
	}
	var inventory struct {
		Apps []dashboardTarget `json:"apps"`
	}
	if err := transport.Decode(file, dashboardConfigLimit, &inventory); err != nil || inventory.Apps == nil || len(inventory.Apps) > dashboardMaxApps {
		return nil, errDashboardInventory
	}
	seen := make(map[string]bool, len(inventory.Apps))
	for _, target := range inventory.Apps {
		if !contract.ValidSlug(target.App) || seen[target.App] || !filepath.IsAbs(target.Socket) || len(target.Socket) >= 104 || strings.ContainsAny(target.Socket, "\x00\r\n\t") {
			return nil, errDashboardInventory
		}
		seen[target.App] = true
	}
	sort.Slice(inventory.Apps, func(i, j int) bool { return inventory.Apps[i].App < inventory.Apps[j].App })
	return inventory.Apps, nil
}

func defaultDashboardInventory() ([]dashboardTarget, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	targets, err := readDashboardInventory(filepath.Join(dir, "yesi", "dashboard.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return targets, err
}
