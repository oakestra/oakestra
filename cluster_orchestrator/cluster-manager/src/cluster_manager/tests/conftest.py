import os
import re
from pathlib import Path
from unittest.mock import patch

import pytest

from ..clients import resource_aggregation

# app_config reads its environment on import; give the tests dummy values.
_app_config = (Path(__file__).parents[1] / "app_config.py").read_text()
for kind, name in re.findall(r'_load_required_env_(int|str)\("(\w+)"\)', _app_config):
    os.environ.setdefault(name, "1" if kind == "int" else "test")


@pytest.fixture(autouse=True)
def candidates_mock():
    with patch.object(resource_aggregation, "candidate_operations") as mock:
        mock.get_candidates.return_value = []
        yield mock
