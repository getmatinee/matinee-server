// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Render node names say nothing about the card behind them, which these tests pin down with an NVIDIA renderD128

package transcode

import (
	"errors"
	"testing"
)

type fakeNode struct {
	vendor   string
	driver   string
	openable bool
}

type fakeDeviceFS struct {
	nodes   map[string]fakeNode
	noSysfs bool
}

func (f fakeDeviceFS) Glob(string) ([]string, error) {
	var paths []string
	for path := range f.nodes {
		paths = append(paths, path)
	}
	return paths, nil
}

func (f fakeDeviceFS) ReadFile(name string) ([]byte, error) {
	if f.noSysfs {
		return nil, errors.New("no such file")
	}
	for path, node := range f.nodes {
		if name == "/sys/class/drm/"+base(path)+"/device/vendor" {
			return []byte(node.vendor + "\n"), nil
		}
	}
	return nil, errors.New("no such file")
}

func (f fakeDeviceFS) Readlink(name string) (string, error) {
	if f.noSysfs {
		return "", errors.New("no such file")
	}
	for path, node := range f.nodes {
		if name == "/sys/class/drm/"+base(path)+"/device/driver" {
			return "/sys/bus/pci/drivers/" + node.driver, nil
		}
	}
	return "", errors.New("no such file")
}

func (f fakeDeviceFS) OpenRW(name string) error {
	if node, ok := f.nodes[name]; ok && node.openable {
		return nil
	}
	return errors.New("permission denied")
}

func base(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[i+1:]
		}
	}
	return path
}

// NVIDIA render nodes are readable by anyone and carry no VAAPI driver, so accepting one reports hardware that fails on the first encode
func TestNvidiaRenderNodeIsNeverIntelHardware(t *testing.T) {
	fsys := fakeDeviceFS{nodes: map[string]fakeNode{
		"/dev/dri/renderD128": {vendor: "0x10de", driver: "nvidia", openable: true},
	}}
	nodes := scanRenderNodes(fsys)
	if len(nodes) != 1 || nodes[0].VendorID != vendorNVIDIA {
		t.Fatalf("scan produced %+v", nodes)
	}
	if _, ok := pickRenderNode(nodes, HWVAAPI); ok {
		t.Error("VAAPI accepted an NVIDIA render node")
	}
	if _, ok := pickRenderNode(nodes, HWQSV); ok {
		t.Error("QSV accepted an NVIDIA render node")
	}
}

func TestPicksTheIntelNodeOnAMixedHost(t *testing.T) {
	fsys := fakeDeviceFS{nodes: map[string]fakeNode{
		"/dev/dri/renderD128": {vendor: "0x10de", driver: "nvidia", openable: true},
		"/dev/dri/renderD129": {vendor: "0x8086", driver: "i915", openable: true},
	}}
	nodes := scanRenderNodes(fsys)
	for _, hw := range []HWAccel{HWQSV, HWVAAPI} {
		node, ok := pickRenderNode(nodes, hw)
		if !ok || node.Path != "/dev/dri/renderD129" {
			t.Errorf("%s picked %q, want the Intel node at renderD129", hw, node.Path)
		}
	}
}

func TestAMDIsVAAPIButNeverQSV(t *testing.T) {
	nodes := scanRenderNodes(fakeDeviceFS{nodes: map[string]fakeNode{
		"/dev/dri/renderD128": {vendor: "0x1002", driver: "amdgpu", openable: true},
	}})
	if _, ok := pickRenderNode(nodes, HWVAAPI); !ok {
		t.Error("VAAPI refused an AMD node")
	}
	if _, ok := pickRenderNode(nodes, HWQSV); ok {
		t.Error("QSV accepted an AMD node, which Quick Sync is not")
	}
}

// Unopenable nodes are a group problem, and selecting one would fail every session instead of falling back to software
func TestUnopenableNodeIsNotPicked(t *testing.T) {
	nodes := scanRenderNodes(fakeDeviceFS{nodes: map[string]fakeNode{
		"/dev/dri/renderD128": {vendor: "0x8086", driver: "i915", openable: false},
	}})
	if nodes[0].Openable || nodes[0].OpenErr == "" {
		t.Fatalf("the scan reported %+v, want it unopenable with a reason", nodes[0])
	}
	if _, ok := pickRenderNode(nodes, HWQSV); ok {
		t.Error("QSV picked a node it cannot open")
	}
}

func TestUnidentifiedNodeFallsToVAAPIOnly(t *testing.T) {
	nodes := scanRenderNodes(fakeDeviceFS{
		nodes:   map[string]fakeNode{"/dev/dri/renderD128": {openable: true}},
		noSysfs: true,
	})
	if _, ok := pickRenderNode(nodes, HWVAAPI); !ok {
		t.Error("VAAPI refused the only node on a host without sysfs")
	}
	if _, ok := pickRenderNode(nodes, HWQSV); ok {
		t.Error("QSV accepted a node whose vendor could not be read")
	}
}

func TestScanOrdersByMinor(t *testing.T) {
	nodes := scanRenderNodes(fakeDeviceFS{nodes: map[string]fakeNode{
		"/dev/dri/renderD130": {vendor: "0x8086", driver: "i915", openable: true},
		"/dev/dri/renderD128": {vendor: "0x8086", driver: "i915", openable: true},
		"/dev/dri/renderD129": {vendor: "0x8086", driver: "i915", openable: true},
	}})
	want := []string{"/dev/dri/renderD128", "/dev/dri/renderD129", "/dev/dri/renderD130"}
	for i, node := range nodes {
		if node.Path != want[i] {
			t.Fatalf("scan order = %v, want %v", nodes, want)
		}
	}
}
