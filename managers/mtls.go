/*
 * Copyright (c) 2026 NetLOX Inc
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at:
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package managers

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
)

// clientCAData returns the client CA bundle of a frontend mTLS rule as loxilb takes it in
// client_ca_cert_data: the PEM, base64 encoded.
//
// The CA travels in the rule rather than as a path to a file of ours. loxilb keeps it in a file
// named after its content, and a rule whose CA changed differs from the installed one, so a new
// CA in the Secret has the rule installed again. A file at a fixed path changed without the rule
// changing, and loxilb never read the new CA.
//
// loxilb reads the CA when it builds the TLS context of the listener (address and port): for the
// first rule of the listener, or for a rule that comes to a listener left without rules. A rule
// installed again while other rules keep the listener doesn't change the CA it uses. So a rule
// with a new CA waits until the rules of other Ingresses with the old one are gone (see
// clientcertpolicy.go).
//
// A loxilb that keeps client CAs in its certificate store gets the CA there instead, and the
// rules name it (see clientca.go). The bundle is checked here all the same.
//
// The bundle is checked the way loxilb checks it, so a CA it would refuse is reported here
// instead of failing the rule.
func clientCAData(bundle []byte) (string, error) {
	const header = "-----BEGIN CERTIFICATE-----"

	rest := bytes.TrimSpace(bundle)
	if len(rest) == 0 {
		return "", fmt.Errorf("client CA is empty")
	}
	for len(rest) > 0 {
		if !bytes.HasPrefix(rest, []byte(header)) {
			return "", fmt.Errorf("client CA must hold PEM certificates only")
		}
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return "", fmt.Errorf("client CA holds invalid PEM")
		}
		// pem.Decode skips a malformed block and returns the next one.
		if bytes.Count(rest[:len(rest)-len(next)], []byte("-----BEGIN ")) != 1 {
			return "", fmt.Errorf("client CA holds invalid PEM")
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return "", fmt.Errorf("client CA holds an invalid certificate: %w", err)
		}
		rest = bytes.TrimSpace(next)
	}

	return base64.StdEncoding.EncodeToString(bundle), nil
}

// boolValue reads an optional flag, unset meaning false.
func boolValue(b *bool) bool {
	return b != nil && *b
}
