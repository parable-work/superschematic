//! Lowercase hexadecimal output and strict, case-insensitive input.

/// Encodes bytes as lowercase hex.
pub fn encode(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &byte in bytes {
        out.push(char::from(HEX[usize::from(byte >> 4)]));
        out.push(char::from(HEX[usize::from(byte & 15)]));
    }
    out
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Error {
    OddLength,
    InvalidDigit,
}

pub(crate) fn decode(text: &str) -> Result<Vec<u8>, Error> {
    let (pairs, rest) = text.as_bytes().as_chunks::<2>();
    if !rest.is_empty() {
        return Err(Error::OddLength);
    }
    pairs
        .iter()
        .map(|&[high, low]| pair(high, low).ok_or(Error::InvalidDigit))
        .collect()
}

fn digit(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

pub(super) fn pair(high: u8, low: u8) -> Option<u8> {
    Some(digit(high)? << 4 | digit(low)?)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn each_byte_round_trips_and_each_escape_needs_two_digits() {
        let bytes: Vec<u8> = (0..=255).collect();
        let encoded = encode(&bytes);
        assert_eq!(decode(&encoded), Ok(bytes.clone()));
        assert_eq!(decode(&encoded.to_ascii_uppercase()), Ok(bytes));
        assert_eq!(decode("0"), Err(Error::OddLength));
        assert_eq!(decode("+1"), Err(Error::InvalidDigit));
        assert_eq!(decode("Zz"), Err(Error::InvalidDigit));
    }
}
