// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Wording of every outbound mail in the five interface languages, with English as the fallback

package email

import "strings"

// The account language wins over the server default and both over English. A catalog id such as de_DE counts by its language
func PickLanguage(candidates ...string) string {
	for _, candidate := range candidates {
		language, _, _ := strings.Cut(candidate, "_")
		if _, ok := catalog[language]; ok {
			return language
		}
	}
	return "en"
}

func tr(lang, key string) string {
	if texts, ok := catalog[lang]; ok {
		if text, ok := texts[key]; ok {
			return text
		}
	}
	return catalog["en"][key]
}

var catalog = map[string]map[string]string{
	"en": {
		"footer":           "Sent by %s. If you didn't request this, you can ignore this email.",
		"verify.subject":   "Verify your email",
		"verify.welcome":   "Welcome to %s.",
		"verify.code":      "Your verification code:",
		"verify.link":      "Or verify your email here:",
		"verify.expires":   "This code expires in 15 minutes.",
		"verify.htmlIntro": "Welcome to %s. Use the code below to finish creating your account.",
		"verify.or":        "Or %s.",
		"verify.linkText":  "verify your email",
		"reset.subject":    "Reset your password",
		"reset.intro":      "Someone asked to reset the password of your %s account.",
		"reset.action":     "Set a new password here:",
		"reset.linkText":   "Set a new password",
		"reset.expires":    "The link is valid for one hour and works once.",
		"welcome.subject":  "Your %s account",
		"welcome.intro":    "An account was created for you on %s.",
		"welcome.username": "Your username: %s",
		"welcome.action":   "Choose your password here:",
		"welcome.linkText": "Choose your password",
		"welcome.expires":  "The link is valid for seven days and works once.",
		"test.subject":     "Test email",
		"test.body1":       "This is a test email from %s.",
		"test.body2":       "If you are reading this, your SMTP settings are working.",
	},
	"de": {
		"footer":           "Gesendet von %s. Wenn du das nicht angefordert hast, kannst du diese E-Mail ignorieren.",
		"verify.subject":   "Bestätige deine E-Mail-Adresse",
		"verify.welcome":   "Willkommen bei %s.",
		"verify.code":      "Dein Bestätigungscode:",
		"verify.link":      "Oder bestätige deine E-Mail-Adresse hier:",
		"verify.expires":   "Dieser Code läuft in 15 Minuten ab.",
		"verify.htmlIntro": "Willkommen bei %s. Gib den Code unten ein, um dein Konto fertig einzurichten.",
		"verify.or":        "Oder %s.",
		"verify.linkText":  "bestätige deine E-Mail-Adresse",
		"reset.subject":    "Passwort zurücksetzen",
		"reset.intro":      "Jemand hat darum gebeten, das Passwort deines %s-Kontos zurückzusetzen.",
		"reset.action":     "Lege hier ein neues Passwort fest:",
		"reset.linkText":   "Neues Passwort festlegen",
		"reset.expires":    "Der Link ist eine Stunde gültig und funktioniert nur einmal.",
		"welcome.subject":  "Dein %s-Konto",
		"welcome.intro":    "Für dich wurde ein Konto auf %s erstellt.",
		"welcome.username": "Dein Benutzername: %s",
		"welcome.action":   "Wähle hier dein Passwort:",
		"welcome.linkText": "Passwort wählen",
		"welcome.expires":  "Der Link ist sieben Tage gültig und funktioniert nur einmal.",
		"test.subject":     "Test-E-Mail",
		"test.body1":       "Das ist eine Test-E-Mail von %s.",
		"test.body2":       "Wenn du das liest, funktionieren deine SMTP-Einstellungen.",
	},
	"fr": {
		"footer":           "Envoyé par %s. Si tu n'as rien demandé, tu peux ignorer cet e-mail.",
		"verify.subject":   "Vérifie ton adresse e-mail",
		"verify.welcome":   "Bienvenue sur %s.",
		"verify.code":      "Ton code de vérification :",
		"verify.link":      "Ou vérifie ton adresse e-mail ici :",
		"verify.expires":   "Ce code expire dans 15 minutes.",
		"verify.htmlIntro": "Bienvenue sur %s. Saisis le code ci-dessous pour terminer la création de ton compte.",
		"verify.or":        "Ou %s.",
		"verify.linkText":  "vérifie ton adresse e-mail",
		"reset.subject":    "Réinitialise ton mot de passe",
		"reset.intro":      "Quelqu'un a demandé la réinitialisation du mot de passe de ton compte %s.",
		"reset.action":     "Choisis un nouveau mot de passe ici :",
		"reset.linkText":   "Choisir un nouveau mot de passe",
		"reset.expires":    "Le lien est valable une heure et ne fonctionne qu'une fois.",
		"welcome.subject":  "Ton compte %s",
		"welcome.intro":    "Un compte a été créé pour toi sur %s.",
		"welcome.username": "Ton nom d'utilisateur : %s",
		"welcome.action":   "Choisis ton mot de passe ici :",
		"welcome.linkText": "Choisir mon mot de passe",
		"welcome.expires":  "Le lien est valable sept jours et ne fonctionne qu'une fois.",
		"test.subject":     "E-mail de test",
		"test.body1":       "Ceci est un e-mail de test envoyé par %s.",
		"test.body2":       "Si tu lis ceci, tes réglages SMTP fonctionnent.",
	},
	"it": {
		"footer":           "Inviato da %s. Se non hai richiesto nulla, puoi ignorare questa e-mail.",
		"verify.subject":   "Verifica il tuo indirizzo e-mail",
		"verify.welcome":   "Ti diamo il benvenuto su %s.",
		"verify.code":      "Il tuo codice di verifica:",
		"verify.link":      "Oppure verifica il tuo indirizzo e-mail qui:",
		"verify.expires":   "Questo codice scade tra 15 minuti.",
		"verify.htmlIntro": "Ti diamo il benvenuto su %s. Inserisci il codice qui sotto per completare la creazione del tuo account.",
		"verify.or":        "Oppure %s.",
		"verify.linkText":  "verifica il tuo indirizzo e-mail",
		"reset.subject":    "Reimposta la tua password",
		"reset.intro":      "Qualcuno ha chiesto di reimpostare la password del tuo account %s.",
		"reset.action":     "Imposta una nuova password qui:",
		"reset.linkText":   "Imposta una nuova password",
		"reset.expires":    "Il link è valido per un'ora e funziona una sola volta.",
		"welcome.subject":  "Il tuo account %s",
		"welcome.intro":    "È stato creato un account per te su %s.",
		"welcome.username": "Il tuo nome utente: %s",
		"welcome.action":   "Scegli la tua password qui:",
		"welcome.linkText": "Scegli la password",
		"welcome.expires":  "Il link è valido per sette giorni e funziona una sola volta.",
		"test.subject":     "E-mail di prova",
		"test.body1":       "Questa è un'e-mail di prova inviata da %s.",
		"test.body2":       "Se stai leggendo questo messaggio, le tue impostazioni SMTP funzionano.",
	},
	"es": {
		"footer":           "Enviado por %s. Si no has pedido nada, puedes ignorar este correo.",
		"verify.subject":   "Verifica tu correo electrónico",
		"verify.welcome":   "Te damos la bienvenida a %s.",
		"verify.code":      "Tu código de verificación:",
		"verify.link":      "O verifica tu correo aquí:",
		"verify.expires":   "Este código caduca en 15 minutos.",
		"verify.htmlIntro": "Te damos la bienvenida a %s. Introduce el código de abajo para terminar de crear tu cuenta.",
		"verify.or":        "O %s.",
		"verify.linkText":  "verifica tu correo",
		"reset.subject":    "Restablece tu contraseña",
		"reset.intro":      "Alguien ha pedido restablecer la contraseña de tu cuenta de %s.",
		"reset.action":     "Elige una nueva contraseña aquí:",
		"reset.linkText":   "Elegir una nueva contraseña",
		"reset.expires":    "El enlace es válido durante una hora y solo funciona una vez.",
		"welcome.subject":  "Tu cuenta de %s",
		"welcome.intro":    "Se ha creado una cuenta para ti en %s.",
		"welcome.username": "Tu nombre de usuario: %s",
		"welcome.action":   "Elige tu contraseña aquí:",
		"welcome.linkText": "Elegir mi contraseña",
		"welcome.expires":  "El enlace es válido durante siete días y solo funciona una vez.",
		"test.subject":     "Correo de prueba",
		"test.body1":       "Este es un correo de prueba enviado desde %s.",
		"test.body2":       "Si estás leyendo esto, tu configuración SMTP funciona.",
	},
}
