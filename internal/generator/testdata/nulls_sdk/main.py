"""Calls the SDK of fixture-nulls-api: the calls of TestNullsEndToEnd."""

import os
from datetime import datetime, timezone

from schemas_fixture_nulls_api_sdk import ClientConfig, FixtureNullsApiSDK
from schemas_types_fixture_nulls_api import (
    CardPlace,
    CreateCardInput,
    MemoInput,
    RestoreCardInput,
    StickerInput,
    UpdateCardBatchInput,
    UpdateCardInput,
)

sdk = FixtureNullsApiSDK(ClientConfig(base_url=os.environ["NULLS_URL"], auth_token="a caller"))

top = sdk.cards.create_card(CreateCardInput(title="top")).id
card = sdk.cards.create_card(CreateCardInput(title="card", note=None)).id

document = {"type": "doc", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "b"}]}]}


def change(**members):
    sdk.cards.update_card(card, UpdateCardInput(**members))


change(
    title="written",
    priority=3,
    parent_id=top,
    note="n",
    passcode="p",
    body=document,
    stage="final",
    estimate=1.5,
    points=2,
    pinned=True,
    due_on="2026-01-02",
    remind_at=datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc),
    tags=["t"],
    data={"k": 1},
)
change(title="kept")
change(note="", passcode="", estimate=0.0, points=0, pinned=False, tags=[])
change(
    parent_id=None,
    note=None,
    passcode=None,
    body=None,
    stage=None,
    estimate=None,
    points=None,
    pinned=None,
    due_on=None,
    remind_at=None,
    tags=None,
    data=None,
)

# A class an operation also answers leaves a None out.
sdk.cards.move_card(card, CardPlace(parent_id=top, note="moved"))
sdk.cards.move_card(card, CardPlace(parent_id=None, note="n"))
sdk.cards.delete_card(card)
sdk.cards.restore_card(card, RestoreCardInput())
sdk.cards.delete_card(card)
# A mapping is sent as the model of it is.
sdk.cards.restore_card(card, {"parentId": None})
sdk.cards.delete_card(card)
sdk.cards.restore_card(card, RestoreCardInput(parent_id=top, note=None))

for note in ("both", None):
    sdk.cards.batch_update_card(UpdateCardBatchInput(ids=[top, card], input=UpdateCardInput(note=note)))

sticker = sdk.stickers.create_sticker(StickerInput(label=None, color="red")).id
sdk.stickers.update_sticker(sticker, StickerInput(label="l"))
sdk.stickers.update_sticker(sticker, StickerInput(color=None))

memo = sdk.memos.create_memo(MemoInput(title="memo", code="c", body=document, link="l", data={"k": 1})).id
sdk.memos.update_memo(memo, MemoInput(code=None, body=None))
sdk.memos.update_memo(memo, MemoInput(link=None, data=None))
