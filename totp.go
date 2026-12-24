package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The operator account can suspend every organisation, so where customers can
// sign up its password alone is not enough: sign-in also needs a six digit code
// from an authenticator app (RFC 6238, SHA-1, 30 seconds).

const totpStep = 30

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func decodeTOTP(secret string) ([]byte, error) {
	key, err := totpEncoding.DecodeString(strings.TrimRight(strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", "")), "="))
	if err != nil || len(key) < 16 {
		return nil, errors.New("the administrator's code secret must be base32 and at least 16 bytes")
	}
	return key, nil
}

func totpCode(key []byte, step int64) string {
	mac := hmac.New(sha1.New, key)
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[at:])&0x7fffffff)%1_000_000)
}

// adminCode accepts each code once, allowing for a clock one step off.
func (a *application) adminCode(code string, now time.Time) bool {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	current := now.Unix() / totpStep
	for step := current - 1; step <= current+1; step++ {
		if step > a.adminCodeStep && subtle.ConstantTimeCompare([]byte(totpCode(a.options.AdminTOTP, step)), []byte(code)) == 1 {
			a.adminCodeStep = step
			return true
		}
	}
	return false
}

// localTOTP reads the secret kept beside the data, creating it the first time.
// The second line can be turned into a QR code.
func localTOTP(dir string) (string, string, error) {
	file := filepath.Join(dir, "admin.totp")
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		key := make([]byte, 20)
		rand.Read(key)
		secret := totpEncoding.EncodeToString(key)
		data = []byte(secret + "\notpauth://totp/Cairn:admin?issuer=Cairn&secret=" + secret + "\n")
		err = writeSecret(file, data)
	}
	if err != nil {
		return "", "", err
	}
	secret, _, _ := strings.Cut(string(data), "\n")
	return secret, file, nil
}

// writeSecret creates a file only its owner can read.
func writeSecret(file string, data []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}
