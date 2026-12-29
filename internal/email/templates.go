// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Renders the text and HTML transactional mails in the language the catalog resolves for the recipient

package email

import (
	"fmt"
	"html"
	"strings"
)

type Message struct {
	Subject string
	Text    string
	HTML    string
}

const (
	paragraphStyle = `style="margin:0 0 14px 0;font-size:15px;line-height:1.6;"`
	mutedStyle     = `style="margin:14px 0 0 0;font-size:13px;color:#7D7468;"`
	linkStyle      = `style="color:#B5502E;"`
)

func layout(lang, product, innerHTML string) string {
	safeProduct := html.EscapeString(product)
	return `<!DOCTYPE html>
<html lang="` + lang + `">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
</head>
<body style="margin:0;padding:0;background-color:#F6F4F0;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background-color:#F6F4F0;padding:24px 12px;">
<tr><td align="center">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:480px;background-color:#ffffff;border:1px solid #E4DFD6;border-top:4px solid #B5502E;border-radius:8px;font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;color:#26221E;">
<tr><td style="padding:20px 28px;border-bottom:1px solid #EEEAE3;">
<span style="font-size:16px;font-weight:600;color:#26221E;">` + safeProduct + `</span>
</td></tr>
<tr><td style="padding:24px 28px;">
` + innerHTML + `
</td></tr>
<tr><td style="padding:16px 28px;border-top:1px solid #EEEAE3;">
<span style="font-size:12px;color:#7D7468;">` + html.EscapeString(fmt.Sprintf(tr(lang, "footer"), product)) + `</span>
</td></tr>
</table>
</td></tr>
</table>
</body>
</html>`
}

func paragraph(text string) string {
	return `<p ` + paragraphStyle + `>` + html.EscapeString(text) + `</p>`
}

func anchor(url, text string) string {
	return `<a href="` + html.EscapeString(url) + `" ` + linkStyle + `>` + html.EscapeString(text) + `</a>`
}

func RegistrationVerification(lang, product, pin, verifyURL string) Message {
	text := strings.Join([]string{
		fmt.Sprintf(tr(lang, "verify.welcome"), product),
		tr(lang, "verify.code") + "\r\n" + pin,
		tr(lang, "verify.link") + "\r\n" + verifyURL,
		tr(lang, "verify.expires"),
	}, "\r\n\r\n") + "\r\n"

	inner := paragraph(fmt.Sprintf(tr(lang, "verify.htmlIntro"), product)) +
		`<p style="margin:0 0 14px 0;font-size:28px;font-weight:700;letter-spacing:4px;color:#B5502E;font-family:'Courier New',monospace;">` + html.EscapeString(pin) + `</p>` +
		`<p ` + paragraphStyle + `>` + fmt.Sprintf(html.EscapeString(tr(lang, "verify.or")), anchor(verifyURL, tr(lang, "verify.linkText"))) + `</p>` +
		`<p ` + mutedStyle + `>` + html.EscapeString(tr(lang, "verify.expires")) + `</p>`

	return Message{Subject: tr(lang, "verify.subject"), Text: text, HTML: layout(lang, product, inner)}
}

func PasswordReset(lang, product, resetURL string) Message {
	return linkMessage(lang, product, tr(lang, "reset.subject"), []string{
		fmt.Sprintf(tr(lang, "reset.intro"), product),
	}, tr(lang, "reset.action"), tr(lang, "reset.linkText"), resetURL, tr(lang, "reset.expires"))
}

// Mail for an account an admin created, carrying the single-use link that sets the password
func Welcome(lang, product, username, setPasswordURL string) Message {
	return linkMessage(lang, product, fmt.Sprintf(tr(lang, "welcome.subject"), product), []string{
		fmt.Sprintf(tr(lang, "welcome.intro"), product),
		fmt.Sprintf(tr(lang, "welcome.username"), username),
	}, tr(lang, "welcome.action"), tr(lang, "welcome.linkText"), setPasswordURL, tr(lang, "welcome.expires"))
}

func SMTPCheck(lang, product string) Message {
	paragraphs := []string{
		fmt.Sprintf(tr(lang, "test.body1"), product),
		tr(lang, "test.body2"),
	}
	var inner, text strings.Builder
	for _, p := range paragraphs {
		inner.WriteString(paragraph(p))
		text.WriteString(p)
		text.WriteString("\r\n\r\n")
	}
	return Message{Subject: tr(lang, "test.subject"), Text: text.String(), HTML: layout(lang, product, inner.String())}
}

func linkMessage(lang, product, subject string, intro []string, action, linkText, url, expires string) Message {
	var inner, text strings.Builder
	for _, p := range intro {
		inner.WriteString(paragraph(p))
		text.WriteString(p)
		text.WriteString("\r\n\r\n")
	}
	fmt.Fprintf(&inner, `<p %s>%s</p><p %s>%s</p>`, paragraphStyle, anchor(url, linkText), mutedStyle, html.EscapeString(expires))
	fmt.Fprintf(&text, "%s\r\n%s\r\n\r\n%s\r\n", action, url, expires)
	return Message{Subject: subject, Text: text.String(), HTML: layout(lang, product, inner.String())}
}
