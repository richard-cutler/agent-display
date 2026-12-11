package helper

import (
	"crypto/des"
	"crypto/rand"
	"errors"
	"math/bits"
)

// VNC authentication (RFB security type 2) is DES with the password as
// the key, each key byte's bits reversed (the classic d3des quirk every
// VNC implementation keeps). Xvnc reads the password from a file that
// holds it encrypted under a fixed key, as vncpasswd -f writes it.

// MaxPassword is the longest VNC password; longer ones are cut by every
// implementation.
const MaxPassword = 8

// obfuscationKey is TigerVNC's fixed key for password files.
var obfuscationKey = []byte{23, 82, 107, 6, 35, 78, 88, 7}

// vncKey turns up to 8 key bytes into a DES key the VNC way.
func vncKey(k []byte) []byte {
	key := make([]byte, 8)
	copy(key, k)
	for i, b := range key {
		key[i] = bits.Reverse8(b)
	}
	return key
}

// ObfuscatePassword returns the content of an Xvnc -PasswordFile for pw.
func ObfuscatePassword(pw string) ([]byte, error) {
	if len(pw) == 0 || len(pw) > MaxPassword {
		return nil, errors.New("a VNC password must be 1 to 8 bytes")
	}
	c, err := des.NewCipher(vncKey(obfuscationKey))
	if err != nil {
		return nil, err
	}
	in := make([]byte, 8)
	copy(in, pw)
	out := make([]byte, 8)
	c.Encrypt(out, in)
	return out, nil
}

// AuthResponse answers a 16-byte VNC authentication challenge with pw.
func AuthResponse(challenge []byte, pw string) ([]byte, error) {
	if len(challenge) != 16 {
		return nil, errors.New("a VNC challenge is 16 bytes")
	}
	if len(pw) > MaxPassword {
		pw = pw[:MaxPassword]
	}
	c, err := des.NewCipher(vncKey([]byte(pw)))
	if err != nil {
		return nil, err
	}
	out := make([]byte, 16)
	c.Encrypt(out[:8], challenge[:8])
	c.Encrypt(out[8:], challenge[8:])
	return out, nil
}

// passwordChars are the characters NewPassword uses.
const passwordChars = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// NewPassword returns a random 8-character VNC password.
func NewPassword() string {
	b := make([]byte, MaxPassword)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = passwordChars[int(b[i])%len(passwordChars)]
	}
	return string(b)
}
