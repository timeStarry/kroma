//! `kroma-engine` headless CLI & persistent NDJSON JSON-RPC worker daemon.
//!
//! - `--worker`: persistent NDJSON stdin/stdout JSON-RPC mode (all diagnostics to stderr).
//! - `--self-check`: fast deterministic engine verification returning compact JSON on stdout.

use std::{
    io::{self, BufReader, BufWriter},
    process::ExitCode,
};

use image::{Rgb, RgbImage};
use kroma_engine::{
    critic::{evaluate_critic_v2, CriticExemptions, CriticInput},
    lut::builtin_looks,
    pipeline::{render_pipeline, RenderOptions},
    recipe::EditRecipe,
    rpc::{run_worker_loop, ENGINE_VERSION},
};
use serde_json::json;

fn run_self_check() -> Result<serde_json::Value, String> {
    let looks = builtin_looks();
    if looks.len() != 10 {
        return Err(format!("Expected 10 built-in looks, found {}", looks.len()));
    }
    for look in looks {
        let s = look.lut.sample_tetrahedral(0.5, 0.5, 0.5);
        if !s.iter().all(|v| v.is_finite() && (0.0..=1.0).contains(v)) {
            return Err(format!("Non-finite LUT sample in {}", look.meta.id));
        }
    }

    let img = RgbImage::from_pixel(32, 32, Rgb([128, 128, 128]));
    let recipe = EditRecipe::default();
    let out = render_pipeline(&img, &recipe, &RenderOptions::default());
    let critic = evaluate_critic_v2(&CriticInput {
        before_srgb: &out.srgb_f32,
        after_srgb: &out.srgb_f32,
        width: out.width,
        height: out.height,
        src_w: 32,
        src_h: 32,
        recipe: &recipe,
        masks: None,
        exif: None,
        exemptions: CriticExemptions::default(),
    })
    .map_err(|e| format!("Identity critic error: {e}"))?;
    if critic.verdict != "PASS" || critic.score != 100 {
        return Err(format!("Unexpected identity critic result: {critic:?}"));
    }

    Ok(json!({
        "ok": true,
        "version": ENGINE_VERSION,
        "looks_count": looks.len(),
        "identity_critic_score": critic.score
    }))
}

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    match args.first().map(String::as_str) {
        Some("--worker") => {
            eprintln!("kroma-engine {ENGINE_VERSION} worker started");
            let stdin = io::stdin();
            let stdout = io::stdout();
            let reader = BufReader::with_capacity(64 * 1024, stdin.lock());
            let writer = BufWriter::new(stdout.lock());
            if let Err(err) = run_worker_loop(reader, writer) {
                eprintln!("kroma-engine worker fatal I/O error: {err}");
                return ExitCode::from(1);
            }
            ExitCode::SUCCESS
        }
        Some("--self-check") => match run_self_check() {
            Ok(summary) => {
                println!("{summary}");
                ExitCode::SUCCESS
            }
            Err(err) => {
                eprintln!("kroma-engine self-check failed: {err}");
                ExitCode::from(1)
            }
        },
        _ => {
            eprintln!(
                "kroma-engine {ENGINE_VERSION}\nUsage:\n  kroma-engine --worker      Run persistent NDJSON JSON-RPC worker\n  kroma-engine --self-check  Run built-in engine diagnostics"
            );
            ExitCode::from(2)
        }
    }
}
