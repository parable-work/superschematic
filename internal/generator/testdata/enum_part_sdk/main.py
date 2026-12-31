"""Calls the SDK of fixture-enum-part-api."""

import json
import os

from schemas_fixture_enum_part_api_sdk import ClientConfig, FixtureEnumPartApiSDK
from schemas_fixture_enum_part_api_sdk.errors import ValidationError
from schemas_types_fixture_enum_part_api.enums import Channel

sdk = FixtureEnumPartApiSDK(ClientConfig(base_url=os.environ["PART_URL"]))
for must, again in ((Channel.Push, None), (Channel.Letter, None), (Channel.Email, Channel.Letter)):
    try:
        view = sdk.notices.by_channel(Channel.Push, must, again)
        print(f"sent: {getattr(view.channel, 'value', view.channel)}")
    except ValidationError as err:
        print(f"refused: {json.dumps(err.errors, separators=(',', ':'))}")
