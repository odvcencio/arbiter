use arbiter_sdk::ArbiterClient;
use serde_json::json;

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let port = std::env::var("ARBITER_SDK_SMOKE_PORT").unwrap_or_else(|_| "18081".into());
    let client = ArbiterClient::connect(format!("127.0.0.1:{port}")).await?;
    let publish = client
        .publish_bundle(
            "rust-smoke",
            r#"
rule Approve {
    when { user.score >= 700 }
    then Approved { tier: "gold" }
}
"#,
        )
        .await?;
    let result = client
        .evaluate_rules_by_name("rust-smoke", json!({"user": {"score": 720}}), "rust-smoke")
        .await?;
    if result.matched.len() != 1 || result.matched[0].action != "Approved" {
        return Err(format!("unexpected evaluate response: {:?}", result).into());
    }
    let bundle = client.get_bundle_by_id(&publish.bundle_id).await?;
    if bundle.rules_artifact.is_empty()
        || bundle
            .bundle
            .ok_or("missing bundle summary")?
            .rules_artifact_sha256
            .len()
            != 64
    {
        return Err("missing compiled rules artifact or digest".into());
    }
    println!("rust sdk ok: {}", publish.bundle_id);
    Ok(())
}
