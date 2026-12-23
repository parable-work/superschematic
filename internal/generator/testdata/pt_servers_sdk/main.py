"""Calls the SDK of fixture-pt-servers-api (#1360)."""

import os

from schemas_fixture_pt_servers_api_sdk import ClientConfig, FixturePtServersApiSDK
from schemas_types_fixture_pt_servers_api import PageTreeMoveToInput

ROW = "018f0000-0000-7000-8000-000000000001"
sdk = FixturePtServersApiSDK(ClientConfig(base_url=os.environ["BATCH_OP_URL"], auth_token="a caller's"))

for given in [{}, {}, {"parent": None}, {"parent": "p1"}]:
    # A model and a mapping are sent alike, and a None that is no value of
    # its field is left out.
    said = {sdk.page.tree.move_to(ROW, sent).position for sent in (PageTreeMoveToInput(**given), given, {"before": None, **given})}
    assert len(said) == 1, (given, said)
    print(said.pop())
