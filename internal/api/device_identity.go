// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One description of a device for every screen that names one, from its own report and the request's user agent

package api

import (
	"strings"
)

// Browsers fill none of it and are described from their user agent alone
type deviceIdentity struct {
	Name       string `json:"name"`
	FormFactor string `json:"form_factor"`
	Platform   string `json:"platform"`
	Model      string `json:"model"`
	OSVersion  string `json:"os_version"`
	AppVersion string `json:"app_version"`
	UserAgent  string `json:"-"`
}

// Empty label means nothing is known, and the client supplies the wording
type deviceDescription struct {
	Label      string `json:"label"`
	Detail     string `json:"detail"`
	FormFactor string `json:"form_factor"`
}

// Devices report their own, since an Android phone, TV and car head unit look alike to a user agent
const (
	formFactorBrowser = "browser"
	formFactorDesktop = "desktop"
	formFactorPhone   = "phone"
	formFactorTablet  = "tablet"
	formFactorTV      = "tv"
)

var browserNames = []struct{ needle, name string }{
	{"edg/", "Edge"}, {"edga/", "Edge"}, {"edgios/", "Edge"},
	{"opr/", "Opera"}, {"opera", "Opera"},
	{"samsungbrowser/", "Samsung Internet"},
	{"firefox/", "Firefox"}, {"fxios/", "Firefox"},
	{"crios/", "Chrome"}, {"chrome/", "Chrome"},
	{"safari/", "Safari"},
}

// Android has to be tested before Linux and iOS before macOS, since both pairs share their user agents
var platformNames = []struct {
	needles    []string
	name       string
	formFactor string
}{
	{[]string{"android"}, "Android", formFactorPhone},
	{[]string{"iphone", "ipod"}, "iOS", formFactorPhone},
	{[]string{"ipad"}, "iPadOS", formFactorTablet},
	{[]string{"mac os x", "macintosh"}, "macOS", formFactorDesktop},
	{[]string{"windows"}, "Windows", formFactorDesktop},
	{[]string{"cros"}, "ChromeOS", formFactorDesktop},
	{[]string{"linux", "x11"}, "Linux", formFactorDesktop},
}

// What our own apps send before they have registered themselves, so their requests are not read as a browser
var agentApps = []struct{ needle, platform, formFactor string }{
	{"matinee tv", "Android TV", formFactorTV},
	{"okhttp/", "Android", formFactorPhone},
	{"dalvik/", "Android", formFactorPhone},
	{"exoplayer", "Android", formFactorPhone},
	{"cfnetwork", "iOS", formFactorPhone},
	{"applecoremedia", "iOS", formFactorPhone},
}

// The browser goes into the name, since no device reports one
func identityFromUserAgent(ua string) deviceIdentity {
	lower := strings.ToLower(strings.TrimSpace(ua))
	if lower == "" {
		return deviceIdentity{}
	}
	for _, app := range agentApps {
		if strings.Contains(lower, app.needle) {
			return deviceIdentity{Platform: app.platform, FormFactor: app.formFactor, UserAgent: ua}
		}
	}
	id := deviceIdentity{FormFactor: formFactorBrowser, UserAgent: ua}
	for _, platform := range platformNames {
		for _, needle := range platform.needles {
			if strings.Contains(lower, needle) {
				id.Platform, id.FormFactor = platform.name, platform.formFactor
				break
			}
		}
		if id.Platform != "" {
			break
		}
	}
	for _, browser := range browserNames {
		if strings.Contains(lower, browser.needle) {
			id.Name = browser.name
			break
		}
	}
	if id.Platform == "" && id.Name == "" {
		return deviceIdentity{UserAgent: ua}
	}
	return id
}

// Self-registered devices go by their own name, browsers by what they run, and silent devices leave both empty
func describeDevice(id deviceIdentity) deviceDescription {
	agent := identityFromUserAgent(id.UserAgent)
	platform, form := id.Platform, id.FormFactor
	if platform == "" {
		platform = agent.Platform
	}
	if form == "" {
		form = agent.FormFactor
	}
	label := id.Name
	if id.Model != "" && genericDeviceName(label, platform, id.Model) {
		label = id.Model
	}
	if label == "" {
		label = browserLabel(agent.Name, platform)
	}
	var detail []string
	if id.Model != "" && !containsFold(label, id.Model) {
		detail = append(detail, id.Model)
	}
	if system := strings.TrimSpace(platform + " " + id.OSVersion); system != "" && !containsFold(label, system) {
		detail = append(detail, system)
	}
	if id.AppVersion != "" {
		detail = append(detail, "Matinee "+id.AppVersion)
	}
	return deviceDescription{Label: label, Detail: strings.Join(detail, ", "), FormFactor: form}
}

// True for a name made of nothing but the platform and the model, such as "Android TV (Philips TA5)", which the model alone says better
func genericDeviceName(name, platform, model string) bool {
	if name == "" || strings.EqualFold(name, platform) {
		return true
	}
	return platform != "" && containsFold(name, platform) && containsFold(name, model)
}

func containsFold(s, part string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(part))
}

func browserLabel(browser, platform string) string {
	switch {
	case browser != "" && platform != "":
		return browser + " on " + platform
	case browser != "":
		return browser
	}
	return platform
}
