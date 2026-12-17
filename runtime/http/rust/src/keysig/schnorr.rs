//! Pure-Rust BIP-340 Schnorr signatures over secp256k1 (#929).
//!
//! Uses `aws_lc_rs::digest::SHA256` for tagged hashes, 4x4 `u128` limb field
//! arithmetic with fast secp256k1 reduction (`2^256 == 2^32 + 977 mod p`),
//! and Jacobian coordinates so scalar multiplication needs only one inversion.

use aws_lc_rs::digest;

/// Little-endian 4-limb 256-bit unsigned integer (`limbs[0]` is least significant).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct U256([u64; 4]);

/// secp256k1 field prime p = 2^256 - 2^32 - 977.
const SECP_P: U256 = U256([
    0xffff_fffe_ffff_fc2f,
    0xffff_ffff_ffff_ffff,
    0xffff_ffff_ffff_ffff,
    0xffff_ffff_ffff_ffff,
]);

/// 2^256 - p = 2^32 + 977.
const SECP_C: u128 = 0x1_0000_03d1;

/// secp256k1 group order n.
const SECP_N: U256 = U256([
    0xbfd2_5e8c_d036_4141,
    0xbaae_dce6_af48_a03b,
    0xffff_ffff_ffff_fffe,
    0xffff_ffff_ffff_ffff,
]);

/// secp256k1 generator G = (Gx, Gy).
const SECP_GX: U256 = U256([
    0x59f2_815b_16f8_1798,
    0x029b_fcdb_2dce_28d9,
    0x55a0_6295_ce87_0b07,
    0x79be_667e_f9dc_bbac,
]);
const SECP_GY: U256 = U256([
    0x9c47_d08f_fb10_d4b8,
    0xfd17_b448_a685_5419,
    0x5da4_fbfc_0e11_08a8,
    0x483a_da77_26a3_c465,
]);

/// (p + 1) / 4 for square roots mod p (since p == 3 mod 4).
const SECP_SQRT_EXP: U256 = U256([
    0xffff_ffff_bfff_ff0c,
    0xffff_ffff_ffff_ffff,
    0xffff_ffff_ffff_ffff,
    0x3fff_ffff_ffff_ffff,
]);

/// p - 2 for Fermat inversion mod p.
const SECP_P_MINUS_2: U256 = U256([
    0xffff_fffe_ffff_fc2d,
    0xffff_ffff_ffff_ffff,
    0xffff_ffff_ffff_ffff,
    0xffff_ffff_ffff_ffff,
]);

impl U256 {
    const ZERO: Self = Self([0, 0, 0, 0]);
    const ONE: Self = Self([1, 0, 0, 0]);

    fn from_u64(v: u64) -> Self {
        Self([v, 0, 0, 0])
    }

    fn from_be_bytes(bytes: &[u8; 32]) -> Self {
        let mut limbs = [0u64; 4];
        for (i, limb) in limbs.iter_mut().enumerate() {
            let start = (3 - i) * 8;
            *limb = u64::from_be_bytes([
                bytes[start],
                bytes[start + 1],
                bytes[start + 2],
                bytes[start + 3],
                bytes[start + 4],
                bytes[start + 5],
                bytes[start + 6],
                bytes[start + 7],
            ]);
        }
        Self(limbs)
    }

    fn to_be_bytes(self) -> [u8; 32] {
        let mut out = [0u8; 32];
        for i in 0..4 {
            let start = (3 - i) * 8;
            out[start..start + 8].copy_from_slice(&self.0[i].to_be_bytes());
        }
        out
    }

    fn is_zero(self) -> bool {
        self == Self::ZERO
    }

    fn is_odd(self) -> bool {
        (self.0[0] & 1) == 1
    }

    fn bit(self, idx: usize) -> bool {
        ((self.0[idx / 64] >> (idx % 64)) & 1) == 1
    }

    fn cmp_val(self, other: Self) -> std::cmp::Ordering {
        for i in (0..4).rev() {
            match self.0[i].cmp(&other.0[i]) {
                std::cmp::Ordering::Equal => {}
                ord => return ord,
            }
        }
        std::cmp::Ordering::Equal
    }

    fn ge(self, other: Self) -> bool {
        self.cmp_val(other) != std::cmp::Ordering::Less
    }

    fn add_with_carry(self, rhs: Self) -> (Self, bool) {
        let mut out = [0u64; 4];
        let mut carry = 0u128;
        for (i, slot) in out.iter_mut().enumerate() {
            let sum = u128::from(self.0[i]) + u128::from(rhs.0[i]) + carry;
            *slot = sum as u64;
            carry = sum >> 64;
        }
        (Self(out), carry != 0)
    }

    fn sub_with_borrow(self, rhs: Self) -> (Self, bool) {
        let mut out = [0u64; 4];
        let mut borrow = 0u128;
        for (i, slot) in out.iter_mut().enumerate() {
            let a = u128::from(self.0[i]);
            let b = u128::from(rhs.0[i]) + borrow;
            if a >= b {
                *slot = (a - b) as u64;
                borrow = 0;
            } else {
                *slot = ((1u128 << 64) + a - b) as u64;
                borrow = 1;
            }
        }
        (Self(out), borrow != 0)
    }

    fn xor(self, rhs: Self) -> Self {
        Self([
            self.0[0] ^ rhs.0[0],
            self.0[1] ^ rhs.0[1],
            self.0[2] ^ rhs.0[2],
            self.0[3] ^ rhs.0[3],
        ])
    }

    fn mod_reduce(mut self, m: Self) -> Self {
        while self.ge(m) {
            self = self.sub_with_borrow(m).0;
        }
        self
    }

    fn mod_add(self, rhs: Self, m: Self) -> Self {
        let (sum, carry) = self.add_with_carry(rhs);
        if carry || sum.ge(m) {
            sum.sub_with_borrow(m).0
        } else {
            sum
        }
    }

    fn mod_sub(self, rhs: Self, m: Self) -> Self {
        let (diff, borrow) = self.sub_with_borrow(rhs);
        if borrow {
            diff.add_with_carry(m).0
        } else {
            diff
        }
    }

    /// Fast 4x4 limb multiplication reduced modulo secp256k1 prime p using
    /// `2^256 == SECP_C (mod p)`.
    fn mul_p(self, rhs: Self) -> Self {
        let mut prod = [0u64; 8];
        for i in 0..4 {
            let mut carry = 0u128;
            let a = u128::from(self.0[i]);
            for j in 0..4 {
                let v = a * u128::from(rhs.0[j]) + u128::from(prod[i + j]) + carry;
                prod[i + j] = v as u64;
                carry = v >> 64;
            }
            prod[i + 4] = carry as u64;
        }
        // First reduction: lo[0..4] + hi[4..8] * SECP_C -> 5 limbs.
        let mut r = [0u64; 5];
        let mut carry = 0u128;
        for i in 0..4 {
            let v = u128::from(prod[i]) + u128::from(prod[i + 4]) * SECP_C + carry;
            r[i] = v as u64;
            carry = v >> 64;
        }
        r[4] = carry as u64;
        // Second reduction: r[0..4] + r[4] * SECP_C -> 4 limbs + small carry.
        let hi_term = u128::from(r[4]) * SECP_C;
        let mut out = [0u64; 4];
        let v0 = u128::from(r[0]) + (hi_term & 0xffff_ffff_ffff_ffff);
        out[0] = v0 as u64;
        let v1 = u128::from(r[1]) + (hi_term >> 64) + (v0 >> 64);
        out[1] = v1 as u64;
        let v2 = u128::from(r[2]) + (v1 >> 64);
        out[2] = v2 as u64;
        let v3 = u128::from(r[3]) + (v2 >> 64);
        out[3] = v3 as u64;
        let mut res = Self(out);
        if (v3 >> 64) != 0 {
            res = res.add_with_carry(Self([SECP_C as u64, 0, 0, 0])).0;
        }
        res.mod_reduce(SECP_P)
    }

    fn sqr_p(self) -> Self {
        self.mul_p(self)
    }

    fn pow_p(self, exp: Self) -> Self {
        let mut res = Self::ONE;
        let mut base = self.mod_reduce(SECP_P);
        for i in 0..256 {
            if exp.bit(i) {
                res = res.mul_p(base);
            }
            base = base.sqr_p();
        }
        res
    }

    fn inv_p(self) -> Self {
        self.pow_p(SECP_P_MINUS_2)
    }

    /// Scalar multiplication modulo n (called only once per sign operation).
    fn mul_n(self, rhs: Self) -> Self {
        let a = self.mod_reduce(SECP_N);
        let mut acc = Self::ZERO;
        let mut cur = a;
        for i in 0..256 {
            if rhs.bit(i) {
                acc = acc.mod_add(cur, SECP_N);
            }
            cur = cur.mod_add(cur, SECP_N);
        }
        acc
    }
}

#[derive(Clone, Copy, Debug)]
struct Affine {
    x: U256,
    y: U256,
}

/// Jacobian projective point `(X, Y, Z)` representing `(X / Z^2, Y / Z^3)`,
/// with `Z == 0` denoting the point at infinity.
#[derive(Clone, Copy, Debug)]
struct Jacobian {
    x: U256,
    y: U256,
    z: U256,
}

impl Jacobian {
    const INFINITY: Self = Self {
        x: U256::ZERO,
        y: U256::ONE,
        z: U256::ZERO,
    };

    fn from_affine(p: Affine) -> Self {
        Self {
            x: p.x,
            y: p.y,
            z: U256::ONE,
        }
    }

    fn is_infinity(self) -> bool {
        self.z.is_zero()
    }

    fn to_affine(self) -> Option<Affine> {
        if self.is_infinity() {
            return None;
        }
        let z_inv = self.z.inv_p();
        let z_inv2 = z_inv.sqr_p();
        let z_inv3 = z_inv2.mul_p(z_inv);
        Some(Affine {
            x: self.x.mul_p(z_inv2),
            y: self.y.mul_p(z_inv3),
        })
    }

    fn double(self) -> Self {
        if self.is_infinity() || self.y.is_zero() {
            return Self::INFINITY;
        }
        // Standard a=0 Jacobian doubling:
        // S = 4*X*Y^2, M = 3*X^2, X' = M^2 - 2*S, Y' = M*(S - X') - 8*Y^4, Z' = 2*Y*Z
        let y2 = self.y.sqr_p();
        let y4 = y2.sqr_p();
        let xy2 = self.x.mul_p(y2);
        let s = xy2.mod_add(xy2, SECP_P);
        let s = s.mod_add(s, SECP_P);
        let x2 = self.x.sqr_p();
        let m = x2.mod_add(x2, SECP_P).mod_add(x2, SECP_P);
        let x3 = m.sqr_p().mod_sub(s.mod_add(s, SECP_P), SECP_P);
        let two_y4 = y4.mod_add(y4, SECP_P);
        let four_y4 = two_y4.mod_add(two_y4, SECP_P);
        let eight_y4 = four_y4.mod_add(four_y4, SECP_P);
        let y3 = m.mul_p(s.mod_sub(x3, SECP_P)).mod_sub(eight_y4, SECP_P);
        let z3 = self.y.mul_p(self.z);
        let z3 = z3.mod_add(z3, SECP_P);
        Self {
            x: x3,
            y: y3,
            z: z3,
        }
    }

    fn add(self, other: Self) -> Self {
        if self.is_infinity() {
            return other;
        }
        if other.is_infinity() {
            return self;
        }
        let z1z1 = self.z.sqr_p();
        let z2z2 = other.z.sqr_p();
        let u1 = self.x.mul_p(z2z2);
        let u2 = other.x.mul_p(z1z1);
        let s1 = self.y.mul_p(other.z).mul_p(z2z2);
        let s2 = other.y.mul_p(self.z).mul_p(z1z1);
        if u1 == u2 {
            return if s1 == s2 {
                self.double()
            } else {
                Self::INFINITY
            };
        }
        let h = u2.mod_sub(u1, SECP_P);
        let r = s2.mod_sub(s1, SECP_P);
        let hh = h.sqr_p();
        let hhh = hh.mul_p(h);
        let v = u1.mul_p(hh);
        let x3 = r
            .sqr_p()
            .mod_sub(hhh, SECP_P)
            .mod_sub(v.mod_add(v, SECP_P), SECP_P);
        let y3 = r
            .mul_p(v.mod_sub(x3, SECP_P))
            .mod_sub(s1.mul_p(hhh), SECP_P);
        let z3 = self.z.mul_p(other.z).mul_p(h);
        Self {
            x: x3,
            y: y3,
            z: z3,
        }
    }
}

fn generator() -> Affine {
    Affine {
        x: SECP_GX,
        y: SECP_GY,
    }
}

fn point_mul_jac(p: Affine, k: U256) -> Jacobian {
    let mut r = Jacobian::INFINITY;
    let mut addend = Jacobian::from_affine(p);
    for i in 0..256 {
        if k.bit(i) {
            r = r.add(addend);
        }
        addend = addend.double();
    }
    r
}

fn lift_x(x: U256) -> Option<Affine> {
    if x.ge(SECP_P) {
        return None;
    }
    let y_sq = x.sqr_p().mul_p(x).mod_add(U256::from_u64(7), SECP_P);
    let y = y_sq.pow_p(SECP_SQRT_EXP);
    if y.sqr_p() != y_sq {
        return None;
    }
    let y_even = if y.is_odd() {
        SECP_P.sub_with_borrow(y).0
    } else {
        y
    };
    Some(Affine { x, y: y_even })
}

fn tagged_hash(tag: &str, parts: &[&[u8]]) -> [u8; 32] {
    let tag_digest = digest::digest(&digest::SHA256, tag.as_bytes());
    let mut ctx = digest::Context::new(&digest::SHA256);
    ctx.update(tag_digest.as_ref());
    ctx.update(tag_digest.as_ref());
    for part in parts {
        ctx.update(part);
    }
    let out = ctx.finish();
    let mut arr = [0u8; 32];
    arr.copy_from_slice(out.as_ref());
    arr
}

pub(crate) fn schnorr_public_key(secret: &[u8]) -> Result<[u8; 32], String> {
    let arr: [u8; 32] = secret
        .try_into()
        .map_err(|_| "keysig: secp256k1 secret must be 32 bytes".to_string())?;
    let d = U256::from_be_bytes(&arr);
    if d.is_zero() || d.ge(SECP_N) {
        return Err("keysig: secp256k1 secret out of range".to_string());
    }
    let p = point_mul_jac(generator(), d)
        .to_affine()
        .ok_or_else(|| "keysig: invalid secp256k1 public point".to_string())?;
    Ok(p.x.to_be_bytes())
}

pub(crate) fn schnorr_sign(secret: &[u8], msg: &[u8], aux: &[u8]) -> Result<[u8; 64], String> {
    let sec_arr: [u8; 32] = secret
        .try_into()
        .map_err(|_| "keysig: secp256k1 secret must be 32 bytes".to_string())?;
    let msg_arr: [u8; 32] = msg
        .try_into()
        .map_err(|_| "keysig: BIP-340 message must be 32 bytes".to_string())?;
    let aux_arr: [u8; 32] = aux
        .try_into()
        .map_err(|_| "keysig: BIP-340 aux randomness must be 32 bytes".to_string())?;

    let d0 = U256::from_be_bytes(&sec_arr);
    if d0.is_zero() || d0.ge(SECP_N) {
        return Err("keysig: secp256k1 secret out of range".to_string());
    }
    let p = point_mul_jac(generator(), d0)
        .to_affine()
        .ok_or_else(|| "keysig: invalid secp256k1 point".to_string())?;
    let d = if p.y.is_odd() {
        SECP_N.sub_with_borrow(d0).0
    } else {
        d0
    };
    let t = U256::from_be_bytes(&tagged_hash("BIP0340/aux", &[&aux_arr])).xor(d);
    let t_bytes = t.to_be_bytes();
    let px_bytes = p.x.to_be_bytes();
    let k0 = U256::from_be_bytes(&tagged_hash(
        "BIP0340/nonce",
        &[&t_bytes, &px_bytes, &msg_arr],
    ))
    .mod_reduce(SECP_N);
    if k0.is_zero() {
        return Err("keysig: BIP-340 nonce is zero".to_string());
    }
    let r = point_mul_jac(generator(), k0)
        .to_affine()
        .ok_or_else(|| "keysig: BIP-340 R is point at infinity".to_string())?;
    let k = if r.y.is_odd() {
        SECP_N.sub_with_borrow(k0).0
    } else {
        k0
    };
    let rx_bytes = r.x.to_be_bytes();
    let e = U256::from_be_bytes(&tagged_hash(
        "BIP0340/challenge",
        &[&rx_bytes, &px_bytes, &msg_arr],
    ))
    .mod_reduce(SECP_N);
    let s = k.mod_add(e.mul_n(d), SECP_N);
    let mut sig = [0u8; 64];
    sig[..32].copy_from_slice(&rx_bytes);
    sig[32..].copy_from_slice(&s.to_be_bytes());
    if !schnorr_verify(&px_bytes, &msg_arr, &sig) {
        return Err("keysig: BIP-340 self-check failed".to_string());
    }
    Ok(sig)
}

pub(crate) fn schnorr_verify(pub_key: &[u8], msg: &[u8], sig: &[u8]) -> bool {
    let Ok(pub_arr): Result<[u8; 32], _> = pub_key.try_into() else {
        return false;
    };
    let Ok(msg_arr): Result<[u8; 32], _> = msg.try_into() else {
        return false;
    };
    let Ok(sig_arr): Result<[u8; 64], _> = sig.try_into() else {
        return false;
    };
    let Some(p) = lift_x(U256::from_be_bytes(&pub_arr)) else {
        return false;
    };
    let r_bytes: [u8; 32] = sig_arr[..32].try_into().unwrap();
    let s_bytes: [u8; 32] = sig_arr[32..].try_into().unwrap();
    let r = U256::from_be_bytes(&r_bytes);
    let s = U256::from_be_bytes(&s_bytes);
    if r.ge(SECP_P) || s.ge(SECP_N) {
        return false;
    }
    let e = U256::from_be_bytes(&tagged_hash(
        "BIP0340/challenge",
        &[&r_bytes, &pub_arr, &msg_arr],
    ))
    .mod_reduce(SECP_N);
    let sg = point_mul_jac(generator(), s);
    let neg_e = if e.is_zero() {
        U256::ZERO
    } else {
        SECP_N.sub_with_borrow(e).0
    };
    let ep = point_mul_jac(p, neg_e);
    let Some(rp) = sg.add(ep).to_affine() else {
        return false;
    };
    !rp.y.is_odd() && rp.x == r
}
