//! Calls the SDK of fixture-nulls-api: the calls of TestNullsEndToEnd.
use schemas_fixture_nulls_api_sdk::types::{
    CardPlace, CardStage, CreateCardInput, MemoInput, RestoreCardInput, RichText, StickerInput, TemporalDateTime,
    UpdateCardBatchInput, UpdateCardInput,
};
use schemas_fixture_nulls_api_sdk::{ClientConfig, FixtureNullsApiSdk};
use serde_json::json;

/// A change of nothing.
const NONE: UpdateCardInput = UpdateCardInput {
    title: None,
    priority: None,
    parent_id: None,
    note: None,
    passcode: None,
    body: None,
    stage: None,
    estimate: None,
    points: None,
    pinned: None,
    due_on: None,
    remind_at: None,
    tags: None,
    data: None,
};

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let sdk = FixtureNullsApiSdk::new(ClientConfig {
        base_url: std::env::var("NULLS_URL").unwrap(),
        ..Default::default()
    })
    .unwrap();
    let create = |title: &str| {
        let input = CreateCardInput {
            title: title.to_string(),
            note: None,
        };
        sdk.cards.create_card(input, None)
    };
    let document = || -> RichText {
        serde_json::from_value(json!({
            "type": "doc",
            "content": [{"type": "paragraph", "content": [{"type": "text", "text": "b"}]}],
        }))
        .unwrap()
    };
    let top = create("top").await.unwrap().id;
    let card = create("card").await.unwrap().id;

    for input in [
        UpdateCardInput {
            title: Some("written".to_string()),
            priority: Some(3),
            parent_id: Some(Some(top)),
            note: Some(Some("n".to_string())),
            passcode: Some(Some("p".to_string())),
            body: Some(Some(document())),
            stage: Some(Some(CardStage::Final)),
            estimate: Some(Some(1.5)),
            points: Some(Some(2)),
            pinned: Some(Some(true)),
            due_on: Some(Some("2026-01-02".to_string())),
            remind_at: Some(Some(TemporalDateTime::parse("2026-01-02T03:04:05Z").unwrap())),
            tags: Some(Some(vec!["t".to_string()])),
            data: Some(json!({"k": 1})),
        },
        UpdateCardInput {
            title: Some("kept".to_string()),
            ..NONE
        },
        UpdateCardInput {
            note: Some(Some(String::new())),
            passcode: Some(Some(String::new())),
            estimate: Some(Some(0.0)),
            points: Some(Some(0)),
            pinned: Some(Some(false)),
            tags: Some(Some(Vec::new())),
            ..NONE
        },
        UpdateCardInput {
            title: None,
            priority: None,
            parent_id: Some(None),
            note: Some(None),
            passcode: Some(None),
            body: Some(None),
            stage: Some(None),
            estimate: Some(None),
            points: Some(None),
            pinned: Some(None),
            due_on: Some(None),
            remind_at: Some(None),
            tags: Some(None),
            data: Some(serde_json::Value::Null),
        },
    ] {
        sdk.cards.update_card(card, input, None).await.unwrap();
    }

    // A class an operation also answers holds one Option.
    for (parent_id, note) in [(Some(top), "moved"), (None, "n")] {
        let place = CardPlace {
            parent_id,
            note: Some(note.to_string()),
        };
        sdk.cards.move_card(card, place, None).await.unwrap();
    }
    for (parent_id, note) in [(None, None), (Some(None), None), (Some(Some(top)), Some(None))] {
        sdk.cards.delete_card(card, None).await.unwrap();
        let place = RestoreCardInput {
            title: None,
            parent_id,
            note,
        };
        sdk.cards.restore_card(card, place, None).await.unwrap();
    }

    for note in [Some("both".to_string()), None] {
        let batch = UpdateCardBatchInput {
            ids: vec![top, card],
            input: UpdateCardInput {
                note: Some(note),
                ..NONE
            },
            on_error: None,
        };
        sdk.cards.batch_update_card(batch, None).await.unwrap();
    }

    let made = StickerInput {
        label: Some(None),
        color: Some(Some("red".to_string())),
    };
    let sticker = sdk.stickers.create_sticker(made, None).await.unwrap().id;
    for (label, color) in [(Some(Some("l".to_string())), None), (None, Some(None))] {
        let change = StickerInput { label, color };
        sdk.stickers.update_sticker(sticker, change, None).await.unwrap();
    }

    let made = MemoInput {
        title: Some("memo".to_string()),
        code: Some(Some("c".to_string())),
        body: Some(Some(document())),
        link: Some(Some("l".to_string())),
        data: Some(json!({"k": 1})),
    };
    let memo = sdk.memos.create_memo(made, None).await.unwrap().id;
    for change in [
        MemoInput {
            title: None,
            code: Some(None),
            body: Some(None),
            link: None,
            data: None,
        },
        MemoInput {
            title: None,
            code: None,
            body: None,
            link: Some(None),
            data: Some(serde_json::Value::Null),
        },
    ] {
        sdk.memos.update_memo(memo, change, None).await.unwrap();
    }
}
