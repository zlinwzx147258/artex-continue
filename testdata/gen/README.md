# testdata/gen — fixture generators that live in the repo

**Why this directory exists.** The R147/R152 image corpus and the Python scripts
that produced it both lived in `/tmp`. A reboot or a temp sweep therefore deleted
the *generator along with its output*, and every full regression run silently
degraded **12 assertions to SKIP** (`R147 fixtures missing`). Nothing failed, so
nothing was noticed; the R147/R152 records were simply discarded, +19 per run.
Committing the generator here makes the corpus a build artifact instead of a
fragile, machine-local leftover.

## Fixtures

| Script | Corpus | Files | Size | Used by |
| --- | --- | --- | --- | --- |
| `r147_gen.py` | `testdata/r147_assets/` | 44 | ~42 MiB | `zz_r147_scenarios_test.go`, `zz_r147_structure_test.go`, `zz_r152_fullsha_test.go` |

The generated directory is **git-ignored** (see `.gitignore`: `/testdata/r147_assets/`).
Only the script is tracked, so the repository does not grow; the ~42 MiB is
materialised on demand and is reproducible from a fixed seed.

## Usage

```bash
python testdata/gen/r147_gen.py              # fill testdata/r147_assets (resumable)
python testdata/gen/r147_gen.py --force      # re-encode everything
python testdata/gen/r147_gen.py --out DIR    # explicit destination
```

A full generation is 44 files / ~42 MiB and takes **~30 s**. Requires
`numpy` + `Pillow`:

```bash
python -m pip install numpy pillow
```

### Interpreter note

`python3` on this host is a **Microsoft Store alias stub** — it prints "Python was
not found" and exits non-zero even though a real interpreter exists. The real one
is `python` (3.14.4) or `%LOCALAPPDATA%\Programs\Python`. The Go test helper
probes `python`, `python3`, `py` in turn and rejects any that cannot
`import numpy, PIL`, so a broken alias is skipped instead of blocking the run.
Override with `ARTEX_PYTHON=/path/to/python`.

## How the tests consume it

`r147Assets()` in `server/zz_r147_e2e_probe_test.go` resolves the corpus in this
order, and **the tests call the script themselves** at step 4:

1. `$ARTEX_R147_ASSETS` or `$R147_ASSETS` — explicit override
2. `<repo>/testdata/r147_assets` — the in-repo default
3. `%TEMP%/r147_assets` — backwards compatibility with the pre-R330 layout
4. none present → run `testdata/gen/r147_gen.py` into `<repo>/testdata/r147_assets`
5. still absent → `t.Skip` naming the exact command to run

So the common case is self-healing: a clean checkout regenerates the corpus on
first use. Note the corpora at (2) and (3) are *not* interchangeable — the
in-repo default wins whenever both exist. Use `ARTEX_R147_ASSETS` to pin a
specific copy.

## Regenerating is verdict-safe

Every gate the probes exercise is structural, not byte-exact, so a regenerated
corpus keeps the same verdicts:

| Fixture | Property the test relies on |
| --- | --- |
| `4k_3840x2160.jpg` | 8.3 Mpx, well under the 64 Mpx / 16384-dim cap |
| `flat_8000.png` | exactly 8000×8000 = 64.0 Mpx, the R83 must-pass geometry |
| `bomb_30000.png` | 30000×30000 = 900 Mpx, **0.87 MiB on disk** (dimension bomb) |
| `img2mb_a/b.jpg` | ~2 MiB each, 4 MiB total ≪ 16 MiB budget |
| `big_00..15.jpg` | 16 × ~1.5 MiB = 24 MiB > 16 MiB budget, each under the 5 MiB cap |
| `sixmb_a/b.jpg` | ~6 MiB each, deliberately over the 5 MiB per-image cap |
| `n_00..20.jpg` | 21 files, deliberately over the 20-image count cap |

The busted fixtures are tuned *relative to* the limits in
`third_party/norma/llm`; if those constants change, re-check the margins before
trusting the verdicts.

## History

Consolidated from `/tmp/r147_gen3.py` + `/tmp/r147_gen4.py` +
`/tmp/r147_gen_fixtures.py` (lost). Changes made in the merge:

* dropped the 16 × `mib_*.jpg` files — **no test reads them** (16 MiB of dead
  weight in the old corpus);
* output defaults to the repo instead of `/tmp`;
* JPEGs are encoded through a real temp file, because PIL's two-pass encoder
  calls `fileno()` and hangs on `BytesIO` (the reason the v1/v2 scripts stalled).