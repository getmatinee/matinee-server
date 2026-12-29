// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the one device description every screen reads, for full reports and for silent browsers

package api

import "testing"

func TestDescribeDevice(t *testing.T) {
	cases := []struct {
		name       string
		identity   deviceIdentity
		wantLabel  string
		wantDetail string
		wantForm   string
	}{
		{
			name: "a phone is named by its owner and carries the rest underneath",
			identity: deviceIdentity{Name: "Annas iPhone", FormFactor: formFactorPhone, Platform: "iOS",
				Model: "iPhone15,3", OSVersion: "18.3", AppVersion: "2.2.1"},
			wantLabel:  "Annas iPhone",
			wantDetail: "iPhone15,3, iOS 18.3, Matinee 2.2.1",
			wantForm:   formFactorPhone,
		},
		{
			name: "a phone without a name of its own falls back to the model, not the platform",
			identity: deviceIdentity{FormFactor: formFactorPhone, Platform: "iOS",
				Model: "iPhone15,3", OSVersion: "18.3"},
			wantLabel:  "iPhone15,3",
			wantDetail: "iOS 18.3",
			wantForm:   formFactorPhone,
		},
		{
			name:       "a browser is named by what it runs",
			identity:   deviceIdentity{UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/141.0.0.0 Safari/537.36"},
			wantLabel:  "Chrome on Windows",
			wantDetail: "",
			wantForm:   formFactorDesktop,
		},
		{
			name:       "an Android browser is not reported as Linux",
			identity:   deviceIdentity{UserAgent: "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Chrome/141.0 Mobile Safari/537.36"},
			wantLabel:  "Chrome on Android",
			wantDetail: "",
			wantForm:   formFactorPhone,
		},
		{
			name:       "an iPhone browser is not reported as macOS",
			identity:   deviceIdentity{UserAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) Version/18.0 Mobile Safari/604.1"},
			wantLabel:  "Safari on iOS",
			wantDetail: "",
			wantForm:   formFactorPhone,
		},
		{
			name:       "an iPad is its own shape",
			identity:   deviceIdentity{UserAgent: "Mozilla/5.0 (iPad; CPU OS 18_0 like Mac OS X) Version/18.0 Safari/604.1"},
			wantLabel:  "Safari on iPadOS",
			wantDetail: "",
			wantForm:   formFactorTablet,
		},
		{
			name: "a TV named after its platform goes by its model, so the platform shows once",
			identity: deviceIdentity{Name: "Android TV", FormFactor: formFactorTV, Platform: "Android TV",
				Model: "Philips Google TV TA5", OSVersion: "14", AppVersion: "2.2.1"},
			wantLabel:  "Philips Google TV TA5",
			wantDetail: "Android TV 14, Matinee 2.2.1",
			wantForm:   formFactorTV,
		},
		{
			name: "a name built from the platform and the model also goes by the model",
			identity: deviceIdentity{Name: "Android TV (Philips Google TV TA5)", FormFactor: formFactorTV, Platform: "Android TV",
				Model: "Philips Google TV TA5", OSVersion: "14"},
			wantLabel:  "Philips Google TV TA5",
			wantDetail: "Android TV 14",
			wantForm:   formFactorTV,
		},
		{
			name:       "the car reports itself, since nothing else could tell it from a phone",
			identity:   deviceIdentity{Name: "Android Auto", FormFactor: "car", Platform: "Android", OSVersion: "15"},
			wantLabel:  "Android Auto",
			wantDetail: "Android 15",
			wantForm:   "car",
		},
		{
			name:      "the TV app is recognized before it has registered anything",
			identity:  deviceIdentity{UserAgent: "Matinee TV/2.2.1 (Android TV)"},
			wantLabel: "Android TV",
			wantForm:  formFactorTV,
		},
		{
			name:      "the phone app media layer is an app, not a browser",
			identity:  deviceIdentity{UserAgent: "okhttp/4.12.0"},
			wantLabel: "Android",
			wantForm:  formFactorPhone,
		},
		{
			name:      "a device that reported nothing leaves the wording to the client",
			identity:  deviceIdentity{},
			wantLabel: "",
		},
		{
			name:      "an agent that says nothing useful names nothing",
			identity:  deviceIdentity{UserAgent: "matinee-cli/1.0"},
			wantLabel: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := describeDevice(tc.identity)
			if got.Label != tc.wantLabel {
				t.Errorf("label = %q, want %q", got.Label, tc.wantLabel)
			}
			if got.Detail != tc.wantDetail {
				t.Errorf("detail = %q, want %q", got.Detail, tc.wantDetail)
			}
			if got.FormFactor != tc.wantForm {
				t.Errorf("form factor = %q, want %q", got.FormFactor, tc.wantForm)
			}
		})
	}
}

// Phone apps send a browser engine's agent, so reported facts must outrank the user agent
func TestReportedFactsOutrankTheUserAgent(t *testing.T) {
	got := describeDevice(deviceIdentity{
		Name: "Annas iPhone", FormFactor: formFactorPhone, Platform: "iOS", OSVersion: "18.3",
		UserAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) Safari/604.1",
	})
	if got.Label != "Annas iPhone" {
		t.Errorf("label = %q, want the reported name", got.Label)
	}
	if got.FormFactor != formFactorPhone {
		t.Errorf("form factor = %q, want the reported one", got.FormFactor)
	}
}
