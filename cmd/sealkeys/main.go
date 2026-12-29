// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package main reads provider keys as a JSON object on stdin and prints the sealed value for sealedDefaultKeys in internal/metadata/defaultkeys.go
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
)

func main() {
	var keys models.MetadataProviderKeys
	decoder := json.NewDecoder(os.Stdin)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&keys); err != nil {
		log.Fatalf("sealkeys: expected a JSON object with fields such as tmdb_api_key: %v", err)
	}
	sealed, err := metadata.SealDefaultKeys(keys)
	if err != nil {
		log.Fatalf("sealkeys: %v", err)
	}
	fmt.Println(sealed)
}
