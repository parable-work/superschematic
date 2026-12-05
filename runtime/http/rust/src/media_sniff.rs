//! Zero-dependency magic-byte media sniffer and header-only image dimension
//! reader (#933, D154), matching `runtime/http/typescript/src/media-sniff.ts`
//! and `runtime/schema/go/rowrefs/media_sniff.go`.

/// Pixel dimensions parsed strictly from image header bytes without decoding
/// pixels.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ImageDimensions {
    pub width: u32,
    pub height: u32,
}

/// Default maximum pixel count (25 MP) for decompression-bomb protection.
pub const DEFAULT_MAX_IMAGE_PIXELS: u64 = 25_000_000;

/// Leading byte window captured for magic-byte sniffing and header dimension
/// inspection.
pub const SNIFF_HEADER_BYTES: usize = 65_536;

fn is_plain_utf8_text(data: &[u8]) -> bool {
    if data.is_empty() {
        return true;
    }
    let mut end = data.len();
    if end >= 1024 {
        for k in 1..=3 {
            if let Some(&b) = data.get(end - k) {
                if (b & 0xc0) != 0x80 {
                    if (b & 0x80) != 0 {
                        end -= k;
                    }
                    break;
                }
            }
        }
    }
    let slice = &data[..end];
    for &b in slice {
        if b == 0 {
            return false;
        }
        if b < 0x20 && !matches!(b, b'\t' | b'\n' | 0x0b | 0x0c | b'\r' | 0x1b) {
            return false;
        }
    }
    std::str::from_utf8(slice).is_ok()
}

fn sniff_iso_bmff(data: &[u8]) -> Option<&'static str> {
    if data.len() < 12 || &data[4..8] != b"ftyp" {
        return None;
    }
    let box_size = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
    let limit = if box_size >= 12 {
        data.len().min(box_size)
    } else {
        data.len().min(64)
    };
    let major = &data[8..12];
    let mut brands = vec![major];
    let mut off = 16;
    while off + 4 <= limit {
        brands.push(&data[off..off + 4]);
        off += 4;
    }
    if brands.iter().any(|b| *b == b"avif" || *b == b"avis") {
        return Some("image/avif");
    }
    if brands
        .iter()
        .any(|b| matches!(*b, b"heic" | b"heix" | b"hevc" | b"mif1" | b"msf1"))
    {
        return Some("image/heic");
    }
    if major == b"qt  " {
        return Some("video/quicktime");
    }
    if major == b"M4A " {
        return Some("audio/mp4");
    }
    Some("video/mp4")
}

fn sniff_zip(data: &[u8]) -> &'static str {
    let sample = &data[..data.len().min(4096)];
    if sample.windows(5).any(|w| w == b"word/") {
        return "application/vnd.openxmlformats-officedocument.wordprocessingml.document";
    }
    if sample.windows(3).any(|w| w == b"xl/") {
        return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet";
    }
    if sample.windows(4).any(|w| w == b"ppt/") {
        return "application/vnd.openxmlformats-officedocument.presentationml.presentation";
    }
    "application/zip"
}

fn sniff_markup(data: &[u8]) -> Option<&'static str> {
    let mut start = 0;
    if data.len() >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
        start = 3;
    }
    while start < data.len() && matches!(data[start], b' ' | b'\t' | b'\n' | b'\r') {
        start += 1;
    }
    if start >= data.len() || data[start] != b'<' {
        return None;
    }
    let end = data.len().min(start + 2048);
    let head = String::from_utf8_lossy(&data[start..end]).to_ascii_lowercase();
    for prefix in [
        "<!doctype html",
        "<html",
        "<head",
        "<body",
        "<script",
        "<iframe",
        "<object",
        "<embed",
        "<style",
        "<title",
        "<meta",
        "<link",
        "<div",
        "<form",
        "<a ",
        "<img ",
    ] {
        if head.starts_with(prefix) {
            return Some("text/html");
        }
    }
    if head.starts_with("<svg") {
        return Some("image/svg+xml");
    }
    if head.starts_with("<?xml") {
        if head.contains("<svg") {
            return Some("image/svg+xml");
        }
        if head.contains("<!doctype html") || head.contains("<html") || head.contains("<script") {
            return Some("text/html");
        }
        return Some("application/xml");
    }
    None
}

/// Sniffs a file's media type from its leading bytes without external
/// dependencies (#933). Explicitly detects executables and HTML/SVG markup so
/// spoofed uploads cannot pass as images or documents.
pub fn sniff_media_type(data: &[u8]) -> &'static str {
    if data.is_empty() {
        return "application/octet-stream";
    }

    // 1. Executables and scripts.
    if data.starts_with(b"\x7fELF") {
        return "application/x-elf";
    }
    if data.starts_with(&[0xfe, 0xed, 0xfa, 0xce])
        || data.starts_with(&[0xce, 0xfa, 0xed, 0xfe])
        || data.starts_with(&[0xfe, 0xed, 0xfa, 0xcf])
        || data.starts_with(&[0xcf, 0xfa, 0xed, 0xfe])
        || data.starts_with(&[0xbe, 0xba, 0xfe, 0xca])
    {
        return "application/x-mach-binary";
    }
    if data.starts_with(&[0xca, 0xfe, 0xba, 0xbe])
        && data.len() >= 8
        && u32::from_be_bytes([data[4], data[5], data[6], data[7]]) < 32
    {
        return "application/x-mach-binary";
    }
    if data.starts_with(b"MZ") && data.len() >= 4 {
        if data.len() >= 64 {
            let pe_off = u32::from_le_bytes([data[60], data[61], data[62], data[63]]) as usize;
            if pe_off.checked_add(4).is_some_and(|end| end <= data.len())
                && &data[pe_off..pe_off + 4] == b"PE\0\0"
            {
                return "application/vnd.microsoft.portable-executable";
            }
        }
        if !is_plain_utf8_text(data) {
            return "application/vnd.microsoft.portable-executable";
        }
    }
    if data.starts_with(b"#!") {
        return "application/x-executable";
    }

    // 2. Images.
    if data.starts_with(&[0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a]) {
        return "image/png";
    }
    if data.starts_with(&[0xff, 0xd8, 0xff]) {
        return "image/jpeg";
    }
    if data.starts_with(b"GIF87a") || data.starts_with(b"GIF89a") {
        return "image/gif";
    }
    if data.len() >= 12 && &data[0..4] == b"RIFF" && &data[8..12] == b"WEBP" {
        return "image/webp";
    }
    if data.starts_with(&[0x49, 0x49, 0x2a, 0x00]) || data.starts_with(&[0x4d, 0x4d, 0x00, 0x2a]) {
        return "image/tiff";
    }
    if data.starts_with(&[0x00, 0x00, 0x01, 0x00]) {
        return "image/x-icon";
    }
    if data.len() >= 18 && data.starts_with(b"BM") {
        let dib = u32::from_le_bytes([data[14], data[15], data[16], data[17]]);
        if matches!(dib, 12 | 40 | 52 | 56 | 108 | 124) {
            return "image/bmp";
        }
    }
    if data.len() >= 3
        && data[0] == b'P'
        && matches!(data[1], b'2' | b'5')
        && matches!(data[2], b'\n' | b'\r' | b' ' | b'\t')
    {
        return "image/x-portable-graymap";
    }

    // 3. ISO-BMFF containers.
    if let Some(iso) = sniff_iso_bmff(data) {
        return iso;
    }

    // 4. Audio and video containers.
    if data.len() >= 12 && &data[0..4] == b"RIFF" && &data[8..12] == b"WAVE" {
        return "audio/wav";
    }
    if data.starts_with(b"OggS") {
        return "audio/ogg";
    }
    if data.starts_with(b"fLaC") {
        return "audio/flac";
    }
    if data.starts_with(b"ID3")
        || (data.len() >= 2
            && data[0] == 0xff
            && matches!(data[1], 0xfb | 0xf3 | 0xf2 | 0xfa | 0xe3 | 0xe2))
    {
        return "audio/mpeg";
    }
    if data.starts_with(&[0x1a, 0x45, 0xdf, 0xa3]) {
        let sample = String::from_utf8_lossy(&data[..data.len().min(4096)]).to_ascii_lowercase();
        return if sample.contains("webm") {
            "video/webm"
        } else {
            "video/x-matroska"
        };
    }

    // 5. Documents and archives.
    if data.starts_with(b"%PDF-") {
        return "application/pdf";
    }
    if data.starts_with(&[b'P', b'K', 0x03, 0x04])
        || data.starts_with(&[b'P', b'K', 0x05, 0x06])
        || data.starts_with(&[b'P', b'K', 0x07, 0x08])
    {
        return sniff_zip(data);
    }
    if data.starts_with(&[0x1f, 0x8b]) {
        return "application/gzip";
    }

    // 6. Markup.
    if let Some(markup) = sniff_markup(data) {
        return markup;
    }

    // 7. Plain UTF-8 text.
    if is_plain_utf8_text(data) {
        return "text/plain";
    }

    "application/octet-stream"
}

fn decode_numeric_entities(input: &str) -> String {
    let bytes = input.as_bytes();
    let mut out = String::with_capacity(input.len());
    let mut i = 0;
    while i < bytes.len() {
        if i + 2 < bytes.len() && bytes[i] == b'&' && bytes[i + 1] == b'#' {
            let mut j = i + 2;
            let (radix, start) = if j < bytes.len() && matches!(bytes[j], b'x' | b'X') {
                (16, j + 1)
            } else {
                (10, j)
            };
            j = start;
            while j < bytes.len()
                && ((radix == 16 && bytes[j].is_ascii_hexdigit())
                    || (radix == 10 && bytes[j].is_ascii_digit()))
            {
                j += 1;
            }
            if j > start {
                let digits = &input[start..j];
                if let Ok(code) = u32::from_str_radix(digits, radix) {
                    if let Some(ch) = char::from_u32(code) {
                        out.push(ch);
                    }
                }
                i = if j < bytes.len() && bytes[j] == b';' {
                    j + 1
                } else {
                    j
                };
                continue;
            }
        }
        if let Some(ch) = input[i..].chars().next() {
            out.push(ch);
            i += ch.len_utf8();
        } else {
            break;
        }
    }
    out
}

/// Reports whether an SVG payload contains scripts, event handlers, or active
/// content (#933).
pub fn has_svg_active_content(data: &[u8]) -> bool {
    let raw = String::from_utf8_lossy(data);
    let normalized = decode_numeric_entities(&raw).to_ascii_lowercase();
    for tag in ["<script", "<foreignobject", "<iframe", "<embed", "<object"] {
        if let Some(idx) = normalized.find(tag) {
            let next = normalized.as_bytes().get(idx + tag.len()).copied();
            if next.is_some_and(|b| b.is_ascii_whitespace() || b == b'/' || b == b'>') {
                return true;
            }
        }
    }
    // Check inline event handler attributes: whitespace + "on" + alpha+ + optional spaces + '='.
    let bytes = normalized.as_bytes();
    for i in 0..bytes.len().saturating_sub(4) {
        if bytes[i].is_ascii_whitespace() && bytes[i + 1] == b'o' && bytes[i + 2] == b'n' {
            let mut j = i + 3;
            while j < bytes.len() && bytes[j].is_ascii_alphabetic() {
                j += 1;
            }
            if j > i + 3 {
                while j < bytes.len() && bytes[j].is_ascii_whitespace() {
                    j += 1;
                }
                if bytes.get(j) == Some(&b'=') {
                    return true;
                }
            }
        }
    }
    let compact: String = normalized
        .chars()
        .filter(|c| !c.is_control() && !c.is_whitespace())
        .collect();
    compact.contains("javascript:")
        || compact.contains("vbscript:")
        || compact.contains("data:text/html")
}

/// Reports whether a sniffed media type is active markup or an executable.
pub fn is_blocked_media_type(media_type: &str) -> bool {
    matches!(
        media_type.to_ascii_lowercase().as_str(),
        "application/x-elf"
            | "application/vnd.microsoft.portable-executable"
            | "application/x-mach-binary"
            | "application/x-executable"
            | "text/html"
            | "text/javascript"
            | "application/javascript"
    )
}

/// Checks whether sniffed bytes match both the declared media type and the
/// table's allowed media types (#933).
pub fn is_sniffed_media_type_compatible(
    declared: &str,
    sniffed: &str,
    allowed: Option<&[String]>,
) -> bool {
    let decl = declared.to_ascii_lowercase();
    let sn = sniffed.to_ascii_lowercase();

    if is_blocked_media_type(&sn) {
        if decl != sn {
            return false;
        }
        return allowed.is_some_and(|list| list.iter().any(|e| e.eq_ignore_ascii_case(&sn)));
    }

    if decl == sn {
        return true;
    }
    if sn == "text/plain" {
        if matches!(
            decl.as_str(),
            "text/markdown" | "text/csv" | "text/calendar" | "application/json" | "application/xml"
        ) {
            return true;
        }
        if decl.starts_with("text/") && decl != "text/html" && decl != "text/javascript" {
            return true;
        }
    }
    if sn == "application/xml" && matches!(decl.as_str(), "text/xml" | "application/xml") {
        return true;
    }
    if sn == "application/zip"
        && (decl.starts_with("application/vnd.openxmlformats-officedocument.")
            || decl.starts_with("application/vnd.oasis.opendocument.")
            || decl == "application/epub+zip")
    {
        return true;
    }
    if matches!(sn.as_str(), "video/mp4" | "video/quicktime" | "audio/mp4")
        && matches!(decl.as_str(), "video/mp4" | "video/quicktime" | "audio/mp4")
    {
        return true;
    }
    if sn == "audio/ogg" && matches!(decl.as_str(), "video/ogg" | "application/ogg") {
        return true;
    }
    if sn == "audio/wav" && matches!(decl.as_str(), "audio/x-wav" | "audio/wave") {
        return true;
    }
    if sn == "image/jpeg" && decl == "image/jpg" {
        return true;
    }
    if sn == "video/webm" && decl == "audio/webm" {
        return true;
    }
    false
}

/// Parses pixel dimensions strictly from image header bytes without decoding
/// pixels (#933). Covers PNG, JPEG, GIF, WebP (VP8/VP8L/VP8X), and BMP.
pub fn read_image_dimensions(data: &[u8]) -> Option<ImageDimensions> {
    // PNG IHDR.
    if data.len() >= 24
        && data.starts_with(&[0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a])
        && &data[12..16] == b"IHDR"
    {
        let width = u32::from_be_bytes([data[16], data[17], data[18], data[19]]);
        let height = u32::from_be_bytes([data[20], data[21], data[22], data[23]]);
        return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
    }

    // GIF.
    if data.len() >= 10 && (data.starts_with(b"GIF87a") || data.starts_with(b"GIF89a")) {
        let width = u32::from(u16::from_le_bytes([data[6], data[7]]));
        let height = u32::from(u16::from_le_bytes([data[8], data[9]]));
        return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
    }

    // WebP.
    if data.len() >= 30 && &data[0..4] == b"RIFF" && &data[8..12] == b"WEBP" {
        match &data[12..16] {
            b"VP8 " => {
                if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
                    let width = u32::from(u16::from_le_bytes([data[26], data[27]]) & 0x3fff);
                    let height = u32::from(u16::from_le_bytes([data[28], data[29]]) & 0x3fff);
                    return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
                }
            }
            b"VP8L" => {
                if data[20] == 0x2f {
                    let bits = u32::from_le_bytes([data[21], data[22], data[23], data[24]]);
                    let width = (bits & 0x3fff) + 1;
                    let height = ((bits >> 14) & 0x3fff) + 1;
                    return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
                }
            }
            b"VP8X" => {
                let width = (u32::from(data[24])
                    | (u32::from(data[25]) << 8)
                    | (u32::from(data[26]) << 16))
                    + 1;
                let height = (u32::from(data[27])
                    | (u32::from(data[28]) << 8)
                    | (u32::from(data[29]) << 16))
                    + 1;
                return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
            }
            _ => {}
        }
        return None;
    }

    // BMP.
    if data.len() >= 26 && data.starts_with(b"BM") {
        let dib = u32::from_le_bytes([data[14], data[15], data[16], data[17]]);
        if dib >= 40 {
            let width = i32::from_le_bytes([data[18], data[19], data[20], data[21]]).unsigned_abs();
            let height =
                i32::from_le_bytes([data[22], data[23], data[24], data[25]]).unsigned_abs();
            return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
        }
        if dib == 12 {
            let width = u32::from(u16::from_le_bytes([data[18], data[19]]));
            let height = u32::from(u16::from_le_bytes([data[20], data[21]]));
            return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
        }
        return None;
    }

    // JPEG SOF0..SOF15.
    if data.len() >= 4 && data[0] == 0xff && data[1] == 0xd8 {
        let mut i = 2usize;
        while i + 1 < data.len() {
            if data[i] != 0xff {
                i += 1;
                continue;
            }
            while i < data.len() && data[i] == 0xff {
                i += 1;
            }
            if i >= data.len() {
                break;
            }
            let marker = data[i];
            i += 1;
            if marker == 0xd9 || marker == 0xda {
                break;
            }
            if marker == 0x01 || (0xd0..=0xd8).contains(&marker) {
                continue;
            }
            if i + 2 > data.len() {
                break;
            }
            let seg_len = usize::from(u16::from_be_bytes([data[i], data[i + 1]]));
            if seg_len < 2 {
                break;
            }
            let is_sof = matches!(
                marker,
                0xc0..=0xc3 | 0xc5..=0xc7 | 0xc9..=0xcb | 0xcd..=0xcf
            );
            if is_sof {
                if i + 7 > data.len() {
                    break;
                }
                let height = u32::from(u16::from_be_bytes([data[i + 3], data[i + 4]]));
                let width = u32::from(u16::from_be_bytes([data[i + 5], data[i + 6]]));
                return (width > 0 && height > 0).then_some(ImageDimensions { width, height });
            }
            i = i.saturating_add(seg_len);
        }
    }

    None
}

#[cfg(test)]
mod tests {
    use super::*;

    fn png_header(w: u32, h: u32) -> Vec<u8> {
        let mut b = vec![
            0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, b'I', b'H', b'D', b'R',
        ];
        b.extend_from_slice(&w.to_be_bytes());
        b.extend_from_slice(&h.to_be_bytes());
        b
    }

    fn jpeg_sof(w: u16, h: u16) -> Vec<u8> {
        vec![
            0xff,
            0xd8,
            0xff,
            0xe0,
            0x00,
            0x02,
            0xff,
            0xc0,
            0x00,
            0x0b,
            0x08,
            (h >> 8) as u8,
            h as u8,
            (w >> 8) as u8,
            w as u8,
            0x01,
            0x01,
            0x11,
            0x00,
            0xff,
            0xd9,
        ]
    }

    fn gif_header(w: u16, h: u16) -> Vec<u8> {
        let mut b = b"GIF89a".to_vec();
        b.extend_from_slice(&w.to_le_bytes());
        b.extend_from_slice(&h.to_le_bytes());
        b
    }

    fn webp_vp8x(w: u32, h: u32) -> Vec<u8> {
        let mut b = vec![0u8; 30];
        b[0..4].copy_from_slice(b"RIFF");
        b[8..12].copy_from_slice(b"WEBP");
        b[12..16].copy_from_slice(b"VP8X");
        let wm = w - 1;
        let hm = h - 1;
        b[24] = wm as u8;
        b[25] = (wm >> 8) as u8;
        b[26] = (wm >> 16) as u8;
        b[27] = hm as u8;
        b[28] = (hm >> 8) as u8;
        b[29] = (hm >> 16) as u8;
        b
    }

    fn ftyp(major: &[u8; 4], compat: &[u8]) -> Vec<u8> {
        let size = (16 + compat.len()) as u32;
        let mut b = Vec::with_capacity(size as usize);
        b.extend_from_slice(&size.to_be_bytes());
        b.extend_from_slice(b"ftyp");
        b.extend_from_slice(major);
        b.extend_from_slice(&0u32.to_be_bytes());
        b.extend_from_slice(compat);
        b
    }

    #[test]
    fn sniffs_valid_media_formats() {
        assert_eq!(sniff_media_type(&jpeg_sof(320, 240)), "image/jpeg");
        assert_eq!(sniff_media_type(&png_header(640, 480)), "image/png");
        assert_eq!(sniff_media_type(&gif_header(100, 50)), "image/gif");
        assert_eq!(sniff_media_type(&webp_vp8x(800, 600)), "image/webp");
        assert_eq!(sniff_media_type(&ftyp(b"avif", b"mif1")), "image/avif");
        assert_eq!(sniff_media_type(&ftyp(b"isom", b"mp41")), "video/mp4");
        assert_eq!(sniff_media_type(&ftyp(b"qt  ", b"")), "video/quicktime");
        assert_eq!(sniff_media_type(&[0x49, 0x44, 0x33, 3, 0]), "audio/mpeg");
        assert_eq!(sniff_media_type(b"OggS\x00\x02"), "audio/ogg");
        assert_eq!(
            sniff_media_type(b"RIFF\x24\x00\x00\x00WAVEfmt "),
            "audio/wav"
        );
        assert_eq!(sniff_media_type(b"fLaC\x00\x00\x00\x22"), "audio/flac");
        assert_eq!(sniff_media_type(b"%PDF-1.7\n"), "application/pdf");
        assert_eq!(
            sniff_media_type(&[0x50, 0x4b, 0x03, 0x04, 0x14, 0x00]),
            "application/zip"
        );
        assert_eq!(
            sniff_media_type(b"Hello, plain UTF-8 text!\n"),
            "text/plain"
        );
        assert_eq!(
            sniff_media_type(b"<svg xmlns=\"http://www.w3.org/2000/svg\"><circle r=\"5\"/></svg>"),
            "image/svg+xml"
        );
    }

    #[test]
    fn refuses_spoofed_executables_and_html() {
        let samples: &[&[u8]] = &[
            &[0x7f, b'E', b'L', b'F', 2, 1, 1, 0],
            &[b'M', b'Z', 0x90, 0x00, 0x03, 0x00],
            &[0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00],
            b"<!DOCTYPE html><html><script>alert(1)</script></html>",
            b"#!/bin/sh\nrm -rf /\n",
        ];
        let imgs = vec!["image/*".to_string()];
        let pdfs = vec!["application/pdf".to_string()];
        for sample in samples {
            let sniffed = sniff_media_type(sample);
            assert!(
                is_blocked_media_type(sniffed),
                "expected blocked: {sniffed}"
            );
            assert!(!is_sniffed_media_type_compatible(
                "image/png",
                sniffed,
                Some(&imgs)
            ));
            assert!(!is_sniffed_media_type_compatible(
                "application/pdf",
                sniffed,
                Some(&pdfs)
            ));
        }
    }

    #[test]
    fn detects_svg_active_content() {
        assert!(!has_svg_active_content(
            b"<svg><circle cx=\"5\" cy=\"5\" r=\"4\"/></svg>"
        ));
        for bad in [
            "<svg><script>alert(1)</script></svg>",
            "<svg onload=\"alert(1)\"></svg>",
            "<svg><a href=\"javascript:alert(1)\">x</a></svg>",
            "<svg><a href=\"&#x6a;avascript:alert(1)\">x</a></svg>",
            "<svg><foreignObject><body/></foreignObject></svg>",
        ] {
            assert!(has_svg_active_content(bad.as_bytes()), "missed: {bad}");
        }
    }

    #[test]
    fn reads_header_only_image_dimensions() {
        assert_eq!(
            read_image_dimensions(&png_header(640, 480)),
            Some(ImageDimensions {
                width: 640,
                height: 480
            })
        );
        assert_eq!(
            read_image_dimensions(&jpeg_sof(1920, 1080)),
            Some(ImageDimensions {
                width: 1920,
                height: 1080
            })
        );
        assert_eq!(
            read_image_dimensions(&gif_header(120, 90)),
            Some(ImageDimensions {
                width: 120,
                height: 90
            })
        );
        assert_eq!(
            read_image_dimensions(&webp_vp8x(4096, 2160)),
            Some(ImageDimensions {
                width: 4096,
                height: 2160
            })
        );
        let bomb = read_image_dimensions(&png_header(50_000, 50_000)).expect("bomb dims");
        assert!(u64::from(bomb.width) * u64::from(bomb.height) > DEFAULT_MAX_IMAGE_PIXELS);
    }
}
