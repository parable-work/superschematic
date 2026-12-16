//! Reference image `FileProcessor` (#933, D159):
//! - Pre-decode decompression-bomb check via header dimension inspection.
//! - JPEG EXIF Orientation parsing (TIFF tag 0x0112), pixel auto-orientation,
//!   and full EXIF/GPS/XMP stripping by clean re-encoding.
//! - Standard 4x3 Base83 BlurHash encoding.
//! - Bounded aspect-preserving thumbnails (JPEG, PNG, WebP).

use std::io::Cursor;
use std::sync::Arc;

use async_trait::async_trait;
use image::imageops::FilterType;
use image::{DynamicImage, ImageFormat, RgbaImage};
use superschematic_http_runtime::media_sniff::{
    read_image_dimensions, sniff_media_type, DEFAULT_MAX_IMAGE_PIXELS,
};
use superschematic_http_runtime::providers::{
    reads_media_type, ExtractedText, FileInput, FileProcessor, InspectOptions, MediaMetadata,
    Preview, PreviewOptions, ProviderDefinition, ProviderInstance, ProviderSettingSpec,
    RuntimeInterface, SanitizeOptions, SanitizeResult,
};
use superschematic_http_runtime::BoxError;

const SUPPORTED: [&str; 4] = ["image/jpeg", "image/png", "image/gif", "image/webp"];

/// Parses TIFF EXIF Orientation (tag 0x0112, 1..=8) from a JPEG APP1 segment.
pub fn read_jpeg_exif_orientation(data: &[u8]) -> u16 {
    if data.len() < 4 || data[0] != 0xff || data[1] != 0xd8 {
        return 1;
    }
    let mut i = 2usize;
    while i + 3 < data.len() {
        if data[i] != 0xff {
            break;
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
        if seg_len < 2 || i + seg_len > data.len() {
            break;
        }
        if marker == 0xe1 && seg_len >= 16 {
            let payload = &data[i + 2..i + seg_len];
            if payload.starts_with(b"Exif\0\0") {
                let tiff = &payload[6..];
                if tiff.len() >= 8 {
                    let le = &tiff[0..2] == b"II";
                    let be = &tiff[0..2] == b"MM";
                    if le || be {
                        let u16_at = |o: usize| {
                            if le {
                                u16::from_le_bytes([tiff[o], tiff[o + 1]])
                            } else {
                                u16::from_be_bytes([tiff[o], tiff[o + 1]])
                            }
                        };
                        let u32_at = |o: usize| {
                            if le {
                                u32::from_le_bytes([tiff[o], tiff[o + 1], tiff[o + 2], tiff[o + 3]])
                            } else {
                                u32::from_be_bytes([tiff[o], tiff[o + 1], tiff[o + 2], tiff[o + 3]])
                            }
                        };
                        let ifd0 = u32_at(4) as usize;
                        if ifd0 + 2 <= tiff.len() {
                            let count = usize::from(u16_at(ifd0));
                            for e in 0..count {
                                let entry = ifd0 + 2 + e * 12;
                                if entry + 12 > tiff.len() {
                                    break;
                                }
                                if u16_at(entry) == 0x0112 {
                                    let val = u16_at(entry + 8);
                                    if (1..=8).contains(&val) {
                                        return val;
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
        i += seg_len;
    }
    1
}

/// Applies EXIF orientation (1..=8) to a decoded image so pixels are upright.
pub fn apply_exif_orientation(img: DynamicImage, orientation: u16) -> DynamicImage {
    match orientation {
        2 => img.fliph(),
        3 => img.rotate180(),
        4 => img.flipv(),
        5 => img.rotate90().fliph(),
        6 => img.rotate90(),
        7 => img.rotate270().fliph(),
        8 => img.rotate270(),
        _ => img,
    }
}

const BASE83: &[u8; 83] =
    b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~";

fn encode_base83(mut value: usize, length: usize) -> String {
    let mut out = vec![b'0'; length];
    for i in (0..length).rev() {
        out[i] = BASE83[value % 83];
        value /= 83;
    }
    String::from_utf8(out).unwrap_or_default()
}

fn srgb_to_linear(v: u8) -> f64 {
    let f = f64::from(v) / 255.0;
    if f <= 0.04045 {
        f / 12.92
    } else {
        ((f + 0.055) / 1.055).powf(2.4)
    }
}

fn linear_to_srgb(v: f64) -> usize {
    let c = v.clamp(0.0, 1.0);
    if c <= 0.0031308 {
        (c * 12.92 * 255.0 + 0.5) as usize
    } else {
        ((1.055 * c.powf(1.0 / 2.4) - 0.055) * 255.0 + 0.5) as usize
    }
}

fn sign_pow(v: f64, exp: f64) -> f64 {
    v.abs().powf(exp).copysign(v)
}

/// Encodes an image into a standard 4x3 component Base83 BlurHash string.
pub fn encode_blurhash(img: &DynamicImage) -> String {
    let small: RgbaImage = img.thumbnail(32, 32).to_rgba8();
    let (w, h) = (small.width() as usize, small.height() as usize);
    let (cx, cy) = (4usize, 3usize);
    let mut factors = Vec::with_capacity(cx * cy);
    for j in 0..cy {
        for i in 0..cx {
            let norm = if i == 0 && j == 0 { 1.0 } else { 2.0 };
            let (mut r, mut g, mut b) = (0.0, 0.0, 0.0);
            for y in 0..h {
                let cos_y = (std::f64::consts::PI * (j * y) as f64 / h as f64).cos();
                for x in 0..w {
                    let basis =
                        norm * (std::f64::consts::PI * (i * x) as f64 / w as f64).cos() * cos_y;
                    let px = small.get_pixel(x as u32, y as u32).0;
                    r += basis * srgb_to_linear(px[0]);
                    g += basis * srgb_to_linear(px[1]);
                    b += basis * srgb_to_linear(px[2]);
                }
            }
            let scale = 1.0 / (w * h) as f64;
            factors.push((r * scale, g * scale, b * scale));
        }
    }
    let dc = factors[0];
    let ac = &factors[1..];
    let mut hash = encode_base83((cx - 1) + (cy - 1) * 9, 1);
    let max_val = if !ac.is_empty() {
        let actual_max = ac.iter().fold(0.0f64, |acc, &(r, g, b)| {
            acc.max(r.abs()).max(g.abs()).max(b.abs())
        });
        let quant_max = ((actual_max * 166.0 - 0.5).floor() as isize).clamp(0, 82) as usize;
        hash.push_str(&encode_base83(quant_max, 1));
        (quant_max + 1) as f64 / 166.0
    } else {
        hash.push_str(&encode_base83(0, 1));
        1.0
    };
    let dc_val = (linear_to_srgb(dc.0) << 16) + (linear_to_srgb(dc.1) << 8) + linear_to_srgb(dc.2);
    hash.push_str(&encode_base83(dc_val, 4));
    for &(r, g, b) in ac {
        let qr = ((sign_pow(r / max_val, 0.5) * 9.0 + 9.5).floor() as isize).clamp(0, 18) as usize;
        let qg = ((sign_pow(g / max_val, 0.5) * 9.0 + 9.5).floor() as isize).clamp(0, 18) as usize;
        let qb = ((sign_pow(b / max_val, 0.5) * 9.0 + 9.5).floor() as isize).clamp(0, 18) as usize;
        hash.push_str(&encode_base83(qr * 19 * 19 + qg * 19 + qb, 2));
    }
    hash
}

fn sha256_hex(bytes: &[u8]) -> String {
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, bytes);
    digest.as_ref().iter().map(|b| format!("{b:02x}")).collect()
}

/// Reference image `FileProcessor` instance.
pub struct Processor {
    pub max_image_pixels: u64,
}

impl Default for Processor {
    fn default() -> Self {
        Self {
            max_image_pixels: DEFAULT_MAX_IMAGE_PIXELS,
        }
    }
}

impl Processor {
    fn check_pixels(&self, bytes: &[u8], override_max: Option<u64>) -> Result<(), BoxError> {
        let cap = override_max.unwrap_or(self.max_image_pixels);
        if let Some(dims) = read_image_dimensions(bytes) {
            let pixels = u64::from(dims.width).saturating_mul(u64::from(dims.height));
            if pixels > cap {
                return Err(format!(
                    "image-media: dimensions {}x{} exceed maxImagePixels {cap}",
                    dims.width, dims.height
                )
                .into());
            }
        }
        Ok(())
    }
}

#[async_trait]
impl FileProcessor for Processor {
    fn media_types(&self) -> Vec<String> {
        SUPPORTED.iter().map(|s| (*s).to_owned()).collect()
    }

    async fn extract_text(&self, _file: &FileInput) -> Result<Option<ExtractedText>, BoxError> {
        Ok(None)
    }

    async fn preview(
        &self,
        file: &FileInput,
        options: &PreviewOptions,
    ) -> Result<Option<Preview>, BoxError> {
        if !reads_media_type(&SUPPORTED, &file.media_type) {
            return Ok(None);
        }
        self.check_pixels(&file.bytes, None)?;
        let decoded = image::load_from_memory(&file.bytes)?;
        let max_w = options.max_width.unwrap_or(320);
        let max_h = options.max_height.unwrap_or(320);
        let thumb = decoded.resize(max_w, max_h, FilterType::Triangle);
        let mut buf = Cursor::new(Vec::new());
        let (fmt, media_type) = match options.format.as_deref() {
            Some("jpeg") => (ImageFormat::Jpeg, "image/jpeg"),
            Some("webp") => (ImageFormat::WebP, "image/webp"),
            _ => (ImageFormat::Png, "image/png"),
        };
        if fmt == ImageFormat::Jpeg {
            DynamicImage::ImageRgb8(thumb.to_rgb8()).write_to(&mut buf, fmt)?;
        } else {
            thumb.write_to(&mut buf, fmt)?;
        }
        Ok(Some(Preview {
            media_type: media_type.to_owned(),
            bytes: buf.into_inner(),
            width: thumb.width(),
            height: thumb.height(),
        }))
    }

    async fn sanitize(
        &self,
        file: &FileInput,
        options: &SanitizeOptions,
    ) -> Result<Option<SanitizeResult>, BoxError> {
        if !reads_media_type(&SUPPORTED, &file.media_type) {
            return Ok(None);
        }
        self.check_pixels(&file.bytes, options.max_image_pixels)?;
        let sniffed = sniff_media_type(&file.bytes);
        let decoded = image::load_from_memory(&file.bytes)?;
        let orientation = if sniffed == "image/jpeg" {
            read_jpeg_exif_orientation(&file.bytes)
        } else {
            1
        };
        let oriented = apply_exif_orientation(decoded, orientation);
        let mut buf = Cursor::new(Vec::new());
        let out_type = if sniffed == "image/jpeg" {
            DynamicImage::ImageRgb8(oriented.to_rgb8()).write_to(&mut buf, ImageFormat::Jpeg)?;
            "image/jpeg"
        } else {
            oriented.write_to(&mut buf, ImageFormat::Png)?;
            "image/png"
        };
        let bytes = buf.into_inner();
        let sha256 = sha256_hex(&bytes);
        let blurhash = encode_blurhash(&oriented);
        Ok(Some(SanitizeResult {
            bytes,
            media_type: out_type.to_owned(),
            sha256,
            metadata: MediaMetadata {
                sniffed_media_type: out_type.to_owned(),
                width: Some(oriented.width()),
                height: Some(oriented.height()),
                duration_ms: None,
                blurhash: Some(blurhash),
            },
            stripped_metadata: true,
        }))
    }

    async fn inspect(
        &self,
        file: &FileInput,
        options: &InspectOptions,
    ) -> Result<Option<MediaMetadata>, BoxError> {
        if !reads_media_type(&SUPPORTED, &file.media_type) {
            return Ok(None);
        }
        self.check_pixels(&file.bytes, None)?;
        let sniffed = sniff_media_type(&file.bytes);
        let dims = read_image_dimensions(&file.bytes);
        let mut meta = MediaMetadata {
            sniffed_media_type: sniffed.to_owned(),
            width: dims.map(|d| d.width),
            height: dims.map(|d| d.height),
            duration_ms: None,
            blurhash: None,
        };
        if options.blurhash {
            let decoded = image::load_from_memory(&file.bytes)?;
            meta.width = Some(decoded.width());
            meta.height = Some(decoded.height());
            meta.blurhash = Some(encode_blurhash(&decoded));
        }
        Ok(Some(meta))
    }
}

/// The provider definition a Rust server links.
pub fn definition() -> ProviderDefinition {
    ProviderDefinition::new("image-media", RuntimeInterface::Files, |settings, _| {
        let max_image_pixels = match settings.optional_text("MAX_IMAGE_PIXELS")? {
            Some(text) => text.parse()?,
            None => DEFAULT_MAX_IMAGE_PIXELS,
        };
        Ok(ProviderInstance::Files(Arc::new(Processor {
            max_image_pixels,
        })))
    })
    .with_setting("MAX_IMAGE_PIXELS", ProviderSettingSpec::plain().optional())
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::RgbImage;

    fn make_exif_jpeg(w: u32, h: u32, orientation: u16) -> Vec<u8> {
        let mut img = RgbImage::new(w, h);
        for y in 0..h {
            for x in 0..w {
                if y < h / 2 && x < w / 2 {
                    img.put_pixel(x, y, image::Rgb([250, 10, 10]));
                } else {
                    img.put_pixel(x, y, image::Rgb([10, 20, 245]));
                }
            }
        }
        let mut raw = Cursor::new(Vec::new());
        DynamicImage::ImageRgb8(img)
            .write_to(&mut raw, ImageFormat::Jpeg)
            .unwrap();
        let base = raw.into_inner();

        let mut tiff = Vec::new();
        tiff.extend_from_slice(b"Exif\0\0");
        tiff.extend_from_slice(b"II");
        tiff.extend_from_slice(&42u16.to_le_bytes());
        tiff.extend_from_slice(&8u32.to_le_bytes());
        tiff.extend_from_slice(&2u16.to_le_bytes());
        // Orientation tag 0x0112
        tiff.extend_from_slice(&0x0112u16.to_le_bytes());
        tiff.extend_from_slice(&3u16.to_le_bytes());
        tiff.extend_from_slice(&1u32.to_le_bytes());
        tiff.extend_from_slice(&orientation.to_le_bytes());
        tiff.extend_from_slice(&0u16.to_le_bytes());
        // GPS tag 0x8825
        tiff.extend_from_slice(&0x8825u16.to_le_bytes());
        tiff.extend_from_slice(&4u16.to_le_bytes());
        tiff.extend_from_slice(&1u32.to_le_bytes());
        tiff.extend_from_slice(&38u32.to_le_bytes());
        tiff.extend_from_slice(&0u32.to_le_bytes());
        tiff.extend_from_slice(b"GPS_LAT=37.7749_LON=-122.4194");

        let mut app1 = Vec::with_capacity(4 + tiff.len());
        app1.extend_from_slice(&[0xff, 0xe1]);
        app1.extend_from_slice(&((2 + tiff.len()) as u16).to_be_bytes());
        app1.extend_from_slice(&tiff);

        let mut out = Vec::with_capacity(base.len() + app1.len());
        out.extend_from_slice(&base[..2]);
        out.extend_from_slice(&app1);
        out.extend_from_slice(&base[2..]);
        out
    }

    #[test]
    fn sanitize_strips_exif_and_bakes_orientation() {
        let proc = Processor::default();
        let raw = make_exif_jpeg(16, 8, 6);
        assert_eq!(read_jpeg_exif_orientation(&raw), 6);
        assert!(raw.windows(4).any(|w| w == b"Exif"));
        assert!(raw.windows(7).any(|w| w == b"GPS_LAT"));

        let res = superschematic_http_runtime::block_on(proc.sanitize(
            &FileInput {
                media_type: "image/jpeg".into(),
                bytes: raw,
                name: Some("phone.jpg".into()),
            },
            &SanitizeOptions {
                strip_exif: true,
                canonicalize_mp4: false,
                max_image_pixels: None,
            },
        ))
        .unwrap()
        .unwrap();

        assert!(res.stripped_metadata);
        assert!(!res.bytes.windows(4).any(|w| w == b"Exif"));
        assert!(!res.bytes.windows(7).any(|w| w == b"GPS_LAT"));
        assert!(!res.bytes.windows(2).any(|w| w == [0xff, 0xe1]));
        assert_eq!(res.metadata.width, Some(8));
        assert_eq!(res.metadata.height, Some(16));
        assert!(res
            .metadata
            .blurhash
            .as_deref()
            .is_some_and(|h| h.len() >= 6));

        let decoded = image::load_from_memory(&res.bytes).unwrap().to_rgb8();
        let px = decoded.get_pixel(6, 1).0;
        assert!(
            px[0] > 180 && px[2] < 80,
            "expected red top-right after 90 CW, got {px:?}"
        );
    }

    #[test]
    fn preview_generates_webp_and_rejects_bomb() {
        let proc = Processor::default();
        let raw = make_exif_jpeg(64, 32, 1);
        let thumb = superschematic_http_runtime::block_on(proc.preview(
            &FileInput {
                media_type: "image/jpeg".into(),
                bytes: raw,
                name: None,
            },
            &PreviewOptions {
                max_width: Some(16),
                max_height: Some(16),
                format: Some("webp".into()),
            },
        ))
        .unwrap()
        .unwrap();
        assert_eq!(thumb.media_type, "image/webp");
        assert_eq!((thumb.width, thumb.height), (16, 8));
        assert_eq!(sniff_media_type(&thumb.bytes), "image/webp");

        let mut bomb = vec![0u8; 33];
        bomb[..8].copy_from_slice(&[0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a]);
        bomb[8..12].copy_from_slice(&13u32.to_be_bytes());
        bomb[12..16].copy_from_slice(b"IHDR");
        bomb[16..20].copy_from_slice(&50_000u32.to_be_bytes());
        bomb[20..24].copy_from_slice(&50_000u32.to_be_bytes());
        let err = superschematic_http_runtime::block_on(proc.sanitize(
            &FileInput {
                media_type: "image/png".into(),
                bytes: bomb,
                name: None,
            },
            &SanitizeOptions {
                strip_exif: true,
                canonicalize_mp4: false,
                max_image_pixels: None,
            },
        ));
        assert!(err.is_err());
    }
}
