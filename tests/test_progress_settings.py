"""Interactive sessions default to progress updates unless told no; an open session changes after its turn."""
from __future__ import annotations

import json


from freeflight import session
from freeflight.runtime import progress


def test_headless_and_older_sessions_stay_off(tmp_path):
    from freeflight.runtime.agent import Agent

    d = session.create(tmp_path, interactive=False)
    assert "progress_updates" not in json.loads((d / "config.json").read_text())
    assert progress.PROMPT not in Agent(d).prompt
    d = session.create(tmp_path, interactive=True)
    cfg = json.loads((d / "config.json").read_text())
    assert cfg["progress_updates"] is True
    del cfg["progress_updates"]                      # written before interactive sessions defaulted to on
    (d / "config.json").write_text(json.dumps(cfg))
    assert progress.PROMPT not in Agent(d).prompt
