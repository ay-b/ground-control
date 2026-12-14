package haul

import (
	"encoding/base64"
	"errors"
	"strings"
)

var pubKeyTypes = map[string]bool{
	"ssh-ed25519": true, "ssh-rsa": true, "ecdsa-sha2-nistp256": true, "ecdsa-sha2-nistp384": true, "ecdsa-sha2-nistp521": true,
	"sk-ssh-ed25519@openssh.com": true,
}

// ValidPubKey accepts an empty key or one authorized_keys line: a whitelisted key type, a base64 body that decodes and an
// optional comment of printable characters without a single quote or a backslash. An options prefix is refused.
func ValidPubKey(k string) error {
	if k == "" {
		return nil
	}
	bad := errors.New("the public key is not valid: give one line of a .pub file")
	if len(k) > 16<<10 {
		return bad
	}
	for _, r := range k {
		if r < ' ' || r == 0x7f || r == '\'' || r == '\\' {
			return bad
		}
	}
	f := strings.SplitN(k, " ", 3)
	if len(f) < 2 || !pubKeyTypes[f[0]] {
		return bad
	}
	if b, err := base64.StdEncoding.DecodeString(f[1]); err != nil || len(b) == 0 {
		return bad
	}
	return nil
}

// pubKeyScript is the start of the remote script that adds the key. The key passed ValidPubKey and is single-quoted.
func pubKeyScript(k string) (string, error) {
	if err := ValidPubKey(k); err != nil || k == "" {
		return "", err
	}
	return "KEY=" + q(k) + `
umask 077; mkdir -p ~/.ssh; touch ~/.ssh/authorized_keys; grep -qxF -- "$KEY" ~/.ssh/authorized_keys || printf '%s\n' "$KEY" >> ~/.ssh/authorized_keys; chmod 700 ~/.ssh; chmod 600 ~/.ssh/authorized_keys
`, nil
}
