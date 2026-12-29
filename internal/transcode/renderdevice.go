// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Which DRM render node belongs to which GPU, since a host with an NVIDIA card also owns a renderD128 no VAAPI driver can open

package transcode

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	vendorIntel  = 0x8086
	vendorAMD    = 0x1002
	vendorNVIDIA = 0x10de
)

// Openable shows a permission problem, VendorID a wrong-GPU one
type RenderNode struct {
	Path     string
	VendorID uint16
	Driver   string
	Openable bool
	OpenErr  string
}

func (n RenderNode) vendorName() string {
	switch n.VendorID {
	case vendorIntel:
		return "Intel"
	case vendorAMD:
		return "AMD"
	case vendorNVIDIA:
		return "NVIDIA"
	}
	return "unknown"
}

func (n RenderNode) String() string {
	driver := n.Driver
	if driver == "" {
		driver = "no driver"
	}
	if strings.EqualFold(driver, n.vendorName()) {
		return fmt.Sprintf("%s (%s)", n.Path, n.vendorName())
	}
	return fmt.Sprintf("%s (%s %s)", n.Path, n.vendorName(), driver)
}

// Opening a device node cannot go through fs.FS, which is why this is its own interface
type deviceFS interface {
	Glob(pattern string) ([]string, error)
	ReadFile(name string) ([]byte, error)
	Readlink(name string) (string, error)
	OpenRW(name string) error
}

type osDeviceFS struct{}

func (osDeviceFS) Glob(pattern string) ([]string, error) { return filepath.Glob(pattern) }
func (osDeviceFS) ReadFile(name string) ([]byte, error)  { return os.ReadFile(name) }
func (osDeviceFS) Readlink(name string) (string, error)  { return os.Readlink(name) }

func (osDeviceFS) OpenRW(name string) error {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func scanRenderNodes(fsys deviceFS) []RenderNode {
	paths, err := fsys.Glob("/dev/dri/renderD*")
	if err != nil {
		return nil
	}
	sort.Slice(paths, func(i, j int) bool { return renderMinor(paths[i]) < renderMinor(paths[j]) })

	nodes := make([]RenderNode, 0, len(paths))
	for _, path := range paths {
		node := RenderNode{Path: path}
		base := filepath.Base(path)
		if raw, err := fsys.ReadFile("/sys/class/drm/" + base + "/device/vendor"); err == nil {
			if id, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(string(raw)), "0x"), 16, 16); err == nil {
				node.VendorID = uint16(id)
			}
		}
		if link, err := fsys.Readlink("/sys/class/drm/" + base + "/device/driver"); err == nil {
			node.Driver = filepath.Base(link)
		}
		if err := fsys.OpenRW(path); err != nil {
			node.OpenErr = err.Error()
		} else {
			node.Openable = true
		}
		nodes = append(nodes, node)
	}
	return nodes
}

func renderMinor(path string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(path), "renderD"))
	if err != nil {
		return 0
	}
	return n
}

// QSV runs on Intel only, VAAPI on Intel or AMD, and neither ever on an NVIDIA node
func pickRenderNode(nodes []RenderNode, hw HWAccel) (RenderNode, bool) {
	var wanted func(RenderNode) bool
	switch hw {
	case HWQSV:
		wanted = func(n RenderNode) bool { return n.VendorID == vendorIntel }
	case HWVAAPI:
		wanted = func(n RenderNode) bool { return n.VendorID == vendorIntel || n.VendorID == vendorAMD }
	default:
		return RenderNode{}, false
	}
	for _, node := range nodes {
		if node.Openable && wanted(node) {
			return node, true
		}
	}
	// Containers without /sys read no vendor, so VAAPI still accepts an unidentified node and the boot probe proves it
	if hw == HWVAAPI {
		for _, node := range nodes {
			if node.Openable && node.VendorID == 0 {
				return node, true
			}
		}
	}
	return RenderNode{}, false
}
