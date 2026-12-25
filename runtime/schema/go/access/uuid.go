package access

import (
	"encoding/hex"
	"math/big"
	"strings"
)

const base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// ParseUUID parses a UUID in either form a principal's id takes:
// hyphenated (36 characters), as a database holds it, or base62 (1 to 22),
// as the wire does.
func ParseUUID(text string) ([16]byte, bool) {
	var out [16]byte
	if len(text) == 36 && text[8] == '-' && text[13] == '-' && text[18] == '-' && text[23] == '-' {
		b, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
		if err != nil || len(b) != 16 {
			return out, false
		}
		copy(out[:], b)
		return out, true
	}
	if len(text) < 1 || len(text) > 22 {
		return out, false
	}
	n := new(big.Int)
	base := big.NewInt(62)
	for _, c := range text {
		i := strings.IndexRune(base62Alphabet, c)
		if i < 0 {
			return out, false
		}
		n.Mul(n, base).Add(n, big.NewInt(int64(i)))
	}
	b := n.Bytes()
	if len(b) > 16 {
		return out, false
	}
	copy(out[16-len(b):], b)
	return out, true
}

// UUIDText is a UUID's hyphenated text in lower case, from either form; ""
// for text that is no UUID.
func UUIDText(text string) string {
	b, ok := ParseUUID(text)
	if !ok {
		return ""
	}
	return FormatUUID(b)
}

// FormatUUID is b as hyphenated text in lower case.
func FormatUUID(b [16]byte) string {
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// UUIDWire is a UUID's base62 wire form, from either form; text itself for
// text that is no UUID.
func UUIDWire(text string) string {
	b, ok := ParseUUID(text)
	if !ok {
		return text
	}
	return base62(b)
}

func base62(b [16]byte) string {
	n := new(big.Int).SetBytes(b[:])
	if n.Sign() == 0 {
		return "0"
	}
	var out []byte
	base := big.NewInt(62)
	mod := new(big.Int)
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		out = append(out, base62Alphabet[mod.Int64()])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}
