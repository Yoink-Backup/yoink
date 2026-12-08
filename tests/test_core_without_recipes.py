"""The core needs no recipe: no Go file of the program or its own tests (cmd/, internal/) reads a recipe's directory
(procedures/) or the chart's recipes (deploy/charts/yoink/recipes), but the chart's own tests of its recipes. A test
that needs a recipe lives beside it in procedures/."""

from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
# a string literal of Go that names a path into procedures/ or the chart's recipes
RECIPE_PATH = re.compile(r'"(?:[^"\\]|\\.)*(?:\bprocedures/|charts/yoink/recipes|^procedures$)(?:[^"\\]|\\.)*"|"procedures"')
CHART_RECIPE_TESTS = {Path("internal/chart/recipes_test.go")}


def test_no_core_go_file_reads_a_recipe() -> None:
    found = []
    for path in sorted([*(ROOT / "cmd").rglob("*.go"), *(ROOT / "internal").rglob("*.go")]):
        relative = path.relative_to(ROOT)
        if relative in CHART_RECIPE_TESTS:
            continue
        for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            code = line.split("//", 1)[0]
            if RECIPE_PATH.search(code):
                found.append(f"{relative}:{number}: {line.strip()}")
    assert found == []


def test_the_guard_finds_a_recipe_path() -> None:
    assert RECIPE_PATH.search('os.ReadFile(filepath.Join("..", "..", "procedures", "object-sets", "values.yaml"))')
    assert RECIPE_PATH.search('os.ReadFile("../../procedures/postgres/values.yaml")')
    assert RECIPE_PATH.search('"deploy/charts/yoink/recipes/postgres.yaml"')
    assert not RECIPE_PATH.search('"procedure"')
