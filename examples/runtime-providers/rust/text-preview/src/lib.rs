//! A file processor with no dependency (D159, D185): the Rust port of
//! `providers/text-preview`. It extracts the text of plain text and
//! Markdown, previews them as an SVG of their first lines, and makes a
//! thumbnail of a greyscale PGM image by averaging blocks of pixels.

use std::sync::Arc;

use async_trait::async_trait;
use superschematic_http_runtime::media_sniff::DEFAULT_MAX_IMAGE_PIXELS;
use superschematic_http_runtime::providers::{
    reads_media_type, ExtractedText, FileInput, FileProcessor, Preview, PreviewOptions,
    ProviderDefinition, ProviderInstance, ProviderSettingSpec, RuntimeInterface,
};
use superschematic_http_runtime::BoxError;

const TEXT: [&str; 2] = ["text/plain", "text/markdown"];
const PGM: &str = "image/x-portable-graymap";

/// A greyscale image: its size and one byte per pixel, rows top to
/// bottom.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Greymap {
    pub width: usize,
    pub height: usize,
    pub pixels: Vec<u8>,
}

// Borrow tokens so reading an ASCII sample doesn't allocate a string.
fn token<'a>(bytes: &'a [u8], at: &mut usize) -> &'a str {
    loop {
        while *at < bytes.len() && bytes[*at].is_ascii_whitespace() {
            *at += 1;
        }
        if bytes.get(*at) != Some(&b'#') {
            break;
        }
        while *at < bytes.len() && bytes[*at] != b'\n' {
            *at += 1;
        }
    }
    let start = *at;
    while *at < bytes.len() && !bytes[*at].is_ascii_whitespace() {
        *at += 1;
    }
    std::str::from_utf8(&bytes[start..*at]).unwrap_or_default()
}

/// Reads a PGM image, P2 (ASCII) or P5 (binary), of up to 255 levels
/// and the runtime image size limit.
pub fn read_pgm(bytes: &[u8]) -> Result<Greymap, BoxError> {
    let mut at = 0;
    let magic = token(bytes, &mut at);
    if magic != "P2" && magic != "P5" {
        return Err(format!("text-preview: {magic:?} is no PGM image").into());
    }
    let width: usize = token(bytes, &mut at).parse().unwrap_or(0);
    let height: usize = token(bytes, &mut at).parse().unwrap_or(0);
    let max: u32 = token(bytes, &mut at).parse().unwrap_or(0);
    if width == 0 || height == 0 || max == 0 || max > 255 {
        return Err("text-preview: the PGM header is not a size and levels under 256".into());
    }
    let count = width
        .checked_mul(height)
        .filter(|&count| count <= DEFAULT_MAX_IMAGE_PIXELS as usize)
        .ok_or("text-preview: the PGM exceeds the pixel limit")?;
    // P5 needs one separator then a byte per pixel. P2 needs at least
    // one separator and one digit per pixel, even without comments.
    let remaining = bytes.len() - at;
    let mut pixels = if magic == "P5" {
        if remaining <= count {
            return Err("text-preview: truncated PGM".into());
        }
        bytes[at + 1..at + 1 + count].to_vec()
    } else {
        if remaining / 2 < count {
            return Err("text-preview: truncated PGM".into());
        }
        let mut pixels = Vec::with_capacity(count);
        for _ in 0..count {
            let value: u8 = token(bytes, &mut at)
                .parse()
                .map_err(|_| "text-preview: invalid PGM sample")?;
            pixels.push(value);
        }
        pixels
    };
    if max != 255 {
        for pixel in &mut pixels {
            *pixel = u8::try_from((u32::from(*pixel) * 255 + max / 2) / max)
                .map_err(|_| "text-preview: invalid PGM sample")?;
        }
    }
    Ok(Greymap {
        width,
        height,
        pixels,
    })
}

/// Writes a greymap as a binary PGM, P5.
pub fn write_pgm(image: &Greymap) -> Vec<u8> {
    let mut out = format!("P5\n{} {}\n255\n", image.width, image.height).into_bytes();
    out.extend_from_slice(&image.pixels);
    out
}

/// The image made no larger than `max_width` by `max_height`, each pixel
/// the mean of the block it covers.
fn shrink(image: &Greymap, max_width: usize, max_height: usize) -> Greymap {
    let factor = 1
        .max(image.width.div_ceil(max_width.max(1)))
        .max(image.height.div_ceil(max_height.max(1)));
    let width = image.width.div_ceil(factor);
    let height = image.height.div_ceil(factor);
    let mut pixels = vec![0u8; width * height];
    for y in 0..height {
        for x in 0..width {
            let (mut sum, mut count) = (0u64, 0u64);
            for sy in y * factor..((y + 1) * factor).min(image.height) {
                for sx in x * factor..((x + 1) * factor).min(image.width) {
                    sum += u64::from(image.pixels[sy * image.width + sx]);
                    count += 1;
                }
            }
            pixels[y * width + x] = u8::try_from((sum + count / 2) / count.max(1)).unwrap_or(255);
        }
    }
    Greymap {
        width,
        height,
        pixels,
    }
}

fn escape_xml(text: &str) -> String {
    text.chars()
        .map(|c| match c {
            '<' | '>' | '&' | '"' | '\'' => format!("&#{};", u32::from(c)),
            other => other.to_string(),
        })
        .collect()
}

/// An SVG of the first lines of `text`.
fn text_preview(text: &str, max_width: u32, max_height: u32) -> Preview {
    const LINE: u32 = 18;
    let fits = ((max_height.saturating_sub(8)) / LINE).max(1) as usize;
    let lines: Vec<&str> = text.lines().take(fits).collect();
    let height = max_height.min(u32::try_from(lines.len()).unwrap_or(u32::MAX) * LINE + 8);
    let chars = (max_width / 8).max(4) as usize;
    let rows: String = lines
        .iter()
        .enumerate()
        .map(|(i, line)| {
            let shown: String = if line.chars().count() > chars {
                line.chars().take(chars - 1).chain(['…']).collect()
            } else {
                (*line).to_owned()
            };
            format!(r#"<text x="4" y="{}">{}</text>"#, (i + 1) * LINE as usize, escape_xml(&shown))
        })
        .collect();
    let svg = format!(
        r##"<svg xmlns="http://www.w3.org/2000/svg" width="{max_width}" height="{height}" font-family="monospace" font-size="13"><rect width="100%" height="100%" fill="#fff"/>{rows}</svg>"##
    );
    Preview {
        media_type: "image/svg+xml".into(),
        bytes: svg.into_bytes(),
        width: max_width,
        height,
    }
}

struct Processor {
    max_chars: usize,
}

#[async_trait]
impl FileProcessor for Processor {
    fn media_types(&self) -> Vec<String> {
        TEXT.iter().chain([&PGM]).map(|t| (*t).to_owned()).collect()
    }

    async fn extract_text(&self, file: &FileInput) -> Result<Option<ExtractedText>, BoxError> {
        if !reads_media_type(&TEXT, &file.media_type) {
            return Ok(None);
        }
        let text = String::from_utf8_lossy(&file.bytes);
        let truncated = text.chars().count() > self.max_chars;
        Ok(Some(ExtractedText {
            text: text.chars().take(self.max_chars).collect(),
            pages: None,
            truncated,
        }))
    }

    async fn preview(&self, file: &FileInput, options: &PreviewOptions) -> Result<Option<Preview>, BoxError> {
        let max_width = options.max_width.unwrap_or(320);
        let max_height = options.max_height.unwrap_or(160);
        if reads_media_type(&TEXT, &file.media_type) {
            return Ok(Some(text_preview(&String::from_utf8_lossy(&file.bytes), max_width, max_height)));
        }
        if reads_media_type(&[PGM], &file.media_type) {
            let thumb = shrink(&read_pgm(&file.bytes)?, max_width as usize, max_height as usize);
            return Ok(Some(Preview {
                media_type: PGM.into(),
                bytes: write_pgm(&thumb),
                width: u32::try_from(thumb.width).unwrap_or(u32::MAX),
                height: u32::try_from(thumb.height).unwrap_or(u32::MAX),
            }));
        }
        Ok(None)
    }
}

/// The definition a server links.
pub fn definition() -> ProviderDefinition {
    ProviderDefinition::new("text-preview", RuntimeInterface::Files, |settings, _| {
        let max_chars = match settings.optional_text("MAX_CHARS")? {
            Some(text) => text.parse()?,
            None => 100_000,
        };
        Ok(ProviderInstance::Files(Arc::new(Processor { max_chars })))
    })
    .with_setting("MAX_CHARS", ProviderSettingSpec::plain().optional())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pgm_input_is_bounded_and_complete() {
        for (input, expected) in [
            ("P2\n5001 5000\n255\n", "pixel limit"),
            ("P5\n5000 5000\n255\n", "truncated"),
            ("P5\n9223372036854775807 3\n255\n", "text-preview"),
            ("P2\n18446744073709551616 1\n255\n", "header"),
            ("P2\n1.5 1\n255\n0 0", "header"),
            ("P2\n2 1\n255\n1", "truncated"),
            ("P2\n2 1\n255\n1 # missing second sample", "sample"),
            ("P2\n1 1\n255\n256", "sample"),
            ("P5\n2 1\n255\n\x00", "truncated"),
            ("P5\n1 1\n1\n\x02", "sample"),
        ] {
            let err = read_pgm(input.as_bytes()).unwrap_err();
            assert!(err.to_string().contains(expected), "{input:?}: {err}");
        }
    }

    #[test]
    fn pgm_scaling_and_binary_samples() {
        let image = read_pgm(b"P2\n# comment\n3 1\n15\n0 8 15").unwrap();
        assert_eq!(image.pixels, [0, 136, 255]);
        let image = read_pgm(b"P5\n3 1\n255\n\n#\x00").unwrap();
        assert_eq!(image.pixels, [10, 35, 0]);
        let image = read_pgm(include_bytes!("../../../fixtures/gradient.pgm")).unwrap();
        let preview = shrink(&image, 4, 4);
        assert_eq!((preview.width, preview.height), (4, 3));
        assert_eq!(&preview.pixels[..4], &[20, 84, 148, 212]);
    }
}
