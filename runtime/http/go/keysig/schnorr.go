package keysig

import (
	"crypto/sha256"
	"errors"
	"math/big"
)

// BIP-340 Schnorr signatures over secp256k1 (#929), on math/big: the Go
// standard library has no secp256k1. Verification handles public data only.
// Signing is not constant time; it serves the signer helpers and the
// golden vectors, and a signer holding a long-lived secret on a shared host
// should sign with a constant-time library instead.

var (
	secpP, _  = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F", 16)
	secpN, _  = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	secpGx, _ = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	secpGy, _ = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
)

// point is an affine secp256k1 point; nil is the point at infinity.
type point struct{ x, y *big.Int }

func pointAdd(p1, p2 *point) *point {
	if p1 == nil {
		return p2
	}
	if p2 == nil {
		return p1
	}
	if p1.x.Cmp(p2.x) == 0 && p1.y.Cmp(p2.y) != 0 {
		return nil
	}
	var lam *big.Int
	if p1.x.Cmp(p2.x) == 0 {
		// 3x^2 / 2y
		num := new(big.Int).Mul(p1.x, p1.x)
		num.Mul(num, big.NewInt(3))
		den := new(big.Int).Lsh(p1.y, 1)
		den.ModInverse(den, secpP)
		lam = num.Mul(num, den)
	} else {
		num := new(big.Int).Sub(p2.y, p1.y)
		den := new(big.Int).Sub(p2.x, p1.x)
		den.Mod(den, secpP)
		den.ModInverse(den, secpP)
		lam = num.Mul(num, den)
	}
	lam.Mod(lam, secpP)
	x3 := new(big.Int).Mul(lam, lam)
	x3.Sub(x3, p1.x)
	x3.Sub(x3, p2.x)
	x3.Mod(x3, secpP)
	y3 := new(big.Int).Sub(p1.x, x3)
	y3.Mul(y3, lam)
	y3.Sub(y3, p1.y)
	y3.Mod(y3, secpP)
	return &point{x3, y3}
}

func pointMul(p *point, k *big.Int) *point {
	var r *point
	for i := k.BitLen() - 1; i >= 0; i-- {
		r = pointAdd(r, r)
		if k.Bit(i) == 1 {
			r = pointAdd(r, p)
		}
	}
	return r
}

func generator() *point { return &point{secpGx, secpGy} }

// liftX returns the point with x coordinate x and an even y, nil when x is
// not on the curve.
func liftX(x *big.Int) *point {
	if x.Cmp(secpP) >= 0 {
		return nil
	}
	ySq := new(big.Int).Exp(x, big.NewInt(3), secpP)
	ySq.Add(ySq, big.NewInt(7))
	ySq.Mod(ySq, secpP)
	exp := new(big.Int).Add(secpP, big.NewInt(1))
	exp.Rsh(exp, 2)
	y := new(big.Int).Exp(ySq, exp, secpP)
	if new(big.Int).Exp(y, big.NewInt(2), secpP).Cmp(ySq) != 0 {
		return nil
	}
	if y.Bit(0) == 1 {
		y.Sub(secpP, y)
	}
	return &point{x, y}
}

func taggedHash(tag string, parts ...[]byte) []byte {
	t := sha256.Sum256([]byte(tag))
	h := sha256.New()
	h.Write(t[:])
	h.Write(t[:])
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func bytes32(n *big.Int) []byte {
	out := make([]byte, 32)
	n.FillBytes(out)
	return out
}

// schnorrPublicKey is the x-only public key of a 32-byte secret.
func schnorrPublicKey(secret []byte) ([]byte, error) {
	d := new(big.Int).SetBytes(secret)
	if len(secret) != 32 || d.Sign() == 0 || d.Cmp(secpN) >= 0 {
		return nil, errors.New("keysig: secp256k1 secret key out of range")
	}
	return bytes32(pointMul(generator(), d).x), nil
}

// schnorrSign signs a 32-byte message per BIP-340 with aux, 32 bytes of
// fresh randomness.
func schnorrSign(secret, msg, aux []byte) ([]byte, error) {
	if len(msg) != 32 || len(aux) != 32 {
		return nil, errors.New("keysig: BIP-340 signs a 32-byte message with 32 bytes of aux randomness")
	}
	d0 := new(big.Int).SetBytes(secret)
	if len(secret) != 32 || d0.Sign() == 0 || d0.Cmp(secpN) >= 0 {
		return nil, errors.New("keysig: secp256k1 secret key out of range")
	}
	p := pointMul(generator(), d0)
	d := new(big.Int).Set(d0)
	if p.y.Bit(0) == 1 {
		d.Sub(secpN, d)
	}
	t := new(big.Int).SetBytes(taggedHash("BIP0340/aux", aux))
	t.Xor(t, d)
	k0 := new(big.Int).SetBytes(taggedHash("BIP0340/nonce", bytes32(t), bytes32(p.x), msg))
	k0.Mod(k0, secpN)
	if k0.Sign() == 0 {
		return nil, errors.New("keysig: BIP-340 nonce is zero")
	}
	r := pointMul(generator(), k0)
	k := new(big.Int).Set(k0)
	if r.y.Bit(0) == 1 {
		k.Sub(secpN, k)
	}
	e := new(big.Int).SetBytes(taggedHash("BIP0340/challenge", bytes32(r.x), bytes32(p.x), msg))
	e.Mod(e, secpN)
	s := new(big.Int).Mul(e, d)
	s.Add(s, k)
	s.Mod(s, secpN)
	sig := append(bytes32(r.x), bytes32(s)...)
	if !schnorrVerify(bytes32(p.x), msg, sig) {
		return nil, errors.New("keysig: BIP-340 signature failed its own check")
	}
	return sig, nil
}

// schnorrVerify checks a BIP-340 signature of a 32-byte message.
func schnorrVerify(pub, msg, sig []byte) bool {
	if len(pub) != 32 || len(msg) != 32 || len(sig) != 64 {
		return false
	}
	p := liftX(new(big.Int).SetBytes(pub))
	if p == nil {
		return false
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if r.Cmp(secpP) >= 0 || s.Cmp(secpN) >= 0 {
		return false
	}
	e := new(big.Int).SetBytes(taggedHash("BIP0340/challenge", sig[:32], pub, msg))
	e.Mod(e, secpN)
	// R = s*G - e*P
	sg := pointMul(generator(), s)
	negE := new(big.Int).Sub(secpN, e)
	negE.Mod(negE, secpN)
	ep := pointMul(p, negE)
	rp := pointAdd(sg, ep)
	if rp == nil || rp.y.Bit(0) == 1 || rp.x.Cmp(r) != 0 {
		return false
	}
	return true
}
