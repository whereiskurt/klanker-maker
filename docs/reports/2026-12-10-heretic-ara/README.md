# Testing an abliterated model with Klanker Maker (2026-12-10)

[`klanker-heretic-ara-report.pdf`](klanker-heretic-ara-report.pdf) is a field report on the
`gpu-heretic-4x` workbench and the model library: `heretic-org/Qwen3.8-27B-heretic-ara` archived with
`km models add`, served with `km-serve`, and measured against stock `Qwen/Qwen3.8-27B-FP8` for
refusals and GSM8K. Explicit refusals fell from 98/100 to 2/100, and GSM8K moved from 0.905 to 0.920,
within one standard error. The runbook it follows is [`docs/heretic.md`](../../heretic.md).

## Rebuild

The PDF is HTML printed by headless Chrome. Snippets and the rendered runbook section are read from
the repo, and GitHub permalinks are pinned to commit `5df7adc4` (the code the run used), so the report
stays a snapshot even as the branch moves.

```bash
cd docs/reports/2026-12-10-heretic-ara
python3 -m venv /tmp/report-venv && /tmp/report-venv/bin/pip install markdown pygments
/tmp/report-venv/bin/python build.py            # writes report.html
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --headless=new --disable-gpu \
  --no-pdf-header-footer --allow-file-access-from-files \
  --print-to-pdf=klanker-heretic-ara-report.pdf "file://$PWD/report.html"
```

`build.py` reads files at the current checkout, not at `5df7adc4`; check the snippets still match
their permalinks before re-printing. `report.html` is a build output and is not committed.
