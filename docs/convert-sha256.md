# SHA1 → SHA256 Conversion

`git-sync convert-sha256` is a one-off migration: it fetches a SHA1
repository, re-hashes every reachable object under SHA256, and writes the
result to a new bare repository on disk, to an existing SHA256 remote, or
both. The source is never modified.

## Quick Start

Convert into a local bare repository (the directory must be missing or
empty):

```bash
git-sync convert-sha256 \
  https://github.com/source-org/source-repo.git \
  /path/to/out.git
```

Convert and push to an empty SHA256 repository on a host:

```bash
GITSYNC_TARGET_TOKEN=xxx git-sync convert-sha256 \
  https://github.com/source-org/source-repo.git \
  https://git.example/new-sha256-repo.git
```

A target containing `://` is a URL; anything else is a directory. Pass
`--target-dir` as well to keep a local copy. Credentials go through the
environment so they stay out of `ps`: `GITSYNC_SOURCE_TOKEN` and
`GITSYNC_TARGET_TOKEN`, or the matching `--source-*` and `--target-*` flags.

Either end can also be any URL whose scheme has a `git-remote-<scheme>`
helper on `PATH`, such as `entire://` with `git-remote-entire` from the
Entire CLI. The helper handles authentication, so the auth flags do not
apply, and `--protocol v1` is refused for a helper source. See
[Remote-helper schemes](usage.md#remote-helper-schemes). SSH is not
supported.

Every branch and every tag is always converted. `--all-refs` adds
`refs/notes/*` and other namespaces, and `--exclude-ref-prefix` subtracts
from those. Pull and merge-request refs stay out even under `--all-refs`
(see [Sharp Edges](#sharp-edges)) unless `--include-pull-refs` is passed.

The output has `extensions.objectformat = sha256` and a
`refs/notes/sha1-origin` ref recording each commit's original SHA1.

## What It Does

1. Lists the in-scope source refs and fetches one self-contained pack
   into a temporary SHA1 store (kept with `--keep-source-objects`).
2. Walks every reachable object. A submodule gitlink fails the run here,
   before any output is written.
3. Initializes a bare SHA256 repository and translates every object in
   dependency order:
   - **Blobs** are re-hashed, content unchanged.
   - **Trees** get each entry's hash translated.
   - **Commits** get `tree` and `parent` translated and the tag in a
     `mergetag` header converted. `gpgsig` and `gpgsig-sha256` are kept.
   - **Tags** get their target translated. A body signature over the SHA1
     form moves into a `gpgsig` header.

   This is git's own conversion for `extensions.compatObjectFormat`
   (`object-file-convert.c`), so every object converts back to its SHA1
   original byte for byte and its signatures keep verifying against that
   form. A commit header git does not know fails the run, since it might
   embed a hash, unless it is listed (see
   [Unknown commit headers](#unknown-commit-headers)).
4. Writes the refs and points HEAD at the source's HEAD, else
   `main`/`master`, else the first branch. Writes the side outputs below.
5. With `--check`, verifies the result (see
   [Verifying the Output](#verifying-the-output)).
6. With a target URL, pushes (see [Pushing](#pushing)).

## Pushing

With a target URL, git-sync checks before converting anything that the
target is reachable and stores SHA256 objects, so a wrong URL, missing
credentials or a SHA1 repository fail in seconds. After the conversion,
and after `--check` and signing when requested, it pushes every converted
ref with all objects, the default branch first, so a host that has no
default branch yet picks it.

- Only refs the target lacks are created. A ref already there at the same
  object is skipped, so rerunning after a failed push resumes it, since
  the conversion is deterministic. The exception is the
  `refs/tags/converted/*` tags `--sign-mode tips` mints: each run signs
  with a new timestamp, so a rerun keeps the tags the target already has.
- A ref the target holds at another object fails the run before anything
  is pushed. Nothing on the target is ever replaced or deleted, so refs
  the host writes for itself, such as Entire's `refs/gittuf/*`, survive.
  Converting from an `entire://` source under `--all-refs` should pass
  `--exclude-ref-prefix refs/gittuf/`, since the new repository writes
  its own.
- Without `--target-dir`, the conversion goes to a temporary directory,
  removed after a successful push. If the push fails, it stays on disk
  and `--json`'s `targetDir` names it.

To push a local conversion by hand, use explicit refspecs, default branch
first. Avoid `git push --mirror` unless the target is empty: it deletes
every target ref the conversion lacks.

```bash
git -C /path/to/out.git push <url> refs/heads/main:refs/heads/main
git -C /path/to/out.git push <url> 'refs/heads/*:refs/heads/*' \
  'refs/tags/*:refs/tags/*' 'refs/notes/sha1-origin:refs/notes/sha1-origin'
```

## Side Outputs

SHA256 hashes share nothing with the SHA1 ones. These outputs bridge the
gap.

**`refs/notes/sha1-origin`** (on by default, `--no-origin-notes` to skip)
holds each commit's original SHA1, keyed by its new hash. Only commits get
notes.

```bash
git -C out.git notes --ref=sha1-origin show <sha256>   # original SHA1
git -C out.git log --notes=sha1-origin
```

**`--write-mapping <path>`** writes a TSV of every translated object,
`sha1<TAB>sha256`, sorted by SHA1. Use it to rewrite SHA1 references in
external systems such as issue trackers or deploy manifests.

**`--rewrite-messages`** replaces 7-to-40-character hex runs in commit and
tag messages with the full SHA256 hash when the run uniquely matches a
commit or tag in the converted set, across branches. A run shorter than 40
characters must hold a letter a to f, so issue numbers and dates stay as
written. Ambiguous prefixes are
left alone and reported on stderr and in `--json`'s
`ambiguousMessageRefs`. Off by default, because a rewritten object no
longer converts back to its SHA1 original and its signatures stop
verifying.

**`--sign-mode tips`** runs `git tag -s converted/<branch> <tip>` for every
converted branch. Each tag is the converter's attestation of that branch's
whole SHA256 history, verifiable with `git verify-tag`. The tag message
names the SHA1 commit the tip came from and the `refs/notes/sha1-origin`
commit, so the signature covers both. Original author
signatures cover only the SHA1 form. Signing uses the target's git signing
config (`user.signingkey`, `gpg.format`, OpenPGP or SSH), or
`--sign-key <id>`. It needs `git` on `PATH`. A signing failure aborts the
run after the conversion, leaving a valid repository without the tags.

## Flags

```
--source-url, --target-dir, --target-url   endpoints (or positional args)
--source-token, --source-username, --source-bearer-token,
--source-insecure-skip-tls-verify          source auth
--source-follow-info-refs-redirect         follow /info/refs cross-host redirects
--target-token, --target-username, --target-bearer-token,
--target-insecure-skip-tls-verify          target auth (push only)

--all-refs                 also convert refs/* outside heads/tags
--exclude-ref-prefix       subtract refs by prefix; repeatable
--include-pull-refs        with --all-refs, also convert pull/merge-request refs

--protocol                 auto, v1, v2
--write-mapping <path>     write the SHA1 → SHA256 TSV
--rewrite-messages         rewrite SHA1 hashes in messages (breaks round trip)
--copy-commit-header <h>   copy header h byte for byte; repeatable
--translate-commit-header <h>  map the one object ID header h holds; repeatable
--no-origin-notes          skip refs/notes/sha1-origin
--check                    verify config, HEAD, refs and git fsck
--verify-tips              also convert every ref tip back to SHA1 and compare
                           with the source (implies --check)
--sign-mode none|tips      sign each branch tip as refs/tags/converted/<branch>
--sign-key <id>            key for git tag -s -u
--keep-source-objects      keep the temporary SHA1 store and conversion
--progress                 live object counts beside the running phase (TTY only)
-q, --quiet                no per-step status lines, only the summary
--json, --verbose
```

Every auth flag has a `GITSYNC_*` environment fallback, such as
`GITSYNC_SOURCE_TOKEN` or `GITSYNC_TARGET_BEARER_TOKEN`, as does
`--protocol` (`GITSYNC_PROTOCOL`).

## Sharp Edges

**Signatures sign the SHA1 form.** They are kept and verify against the SHA1
form, which converting back reproduces. `git verify-commit` in the SHA256
repository looks for a `gpgsig-sha256` signature, which only commits made
after the cutover carry. Earlier versions of this command stripped
signatures and `mergetag` headers and rewrote messages, so their output
does not convert back; `refs/notes/sha1-origin` still records the origin.

**Submodules are not supported yet.** Any submodule gitlink in the
converted history fails the run before anything is written, and the error
names the submodule. A gitlink names a commit in the repository
`.gitmodules` points at, which still serves SHA1 objects, so a gitlink
rewritten to SHA256 would name a commit no clone can fetch.

**Replace refs and source notes detach.** `refs/replace/<sha1>` and the
entries of source `refs/notes/*` trees are named by SHA1 hashes, so they no
longer attach to anything. Use `refs/notes/sha1-origin` instead.

**Pull/merge-request refs are excluded by default.** `refs/pull/*`,
`refs/pull-requests/*` and `refs/merge-requests/*` hold unreviewed code
proposed from forks. A destination host may expose them as ordinary refs,
republishing that code as part of the repository. The run prints how many
it dropped.

### Unknown commit headers

git converts only the commit headers it knows, and refuses any other, since
one might embed an object ID. git-sync does the same, except:

- `change-id`, written by jj, is always copied. Its value uses only the
  letters k to z, so it never holds a hash.
- `--copy-commit-header <h>` copies `h` byte for byte, continuation lines
  included. Use it only for a header whose value never holds a hash.
- `--translate-commit-header <h>` maps a header whose value is one object
  ID, as for `parent`. The object it names must be reachable from a
  converted ref, or the run fails. git does not follow these headers,
  so no ref would keep such an object on the target.

A listed commit still converts back to its SHA1 original byte for byte,
provided the way back is given the same lists. Pass the same flags to
`sync` when [keeping the SHA1 repository](#keeping-the-sha1-repository-as-a-reference).
The notes commit of `refs/notes/sha1-origin` records the lists, one
`Copy-Commit-Header:` or `Translate-Commit-Header:` line per header, and
`sync` fails when it is given other lists.
git's own conversion still refuses these commits, so a repository with
`extensions.compatObjectFormat` cannot map them.
`refs/notes/sha1-origin` and `--write-mapping` record them anyway.

## Operational Notes

**One-off and deterministic.** There is no incremental mode. Runs against
the same source state produce identical hashes, including the notes ref,
whose commit time is the Unix epoch or `SOURCE_DATE_EPOCH`.

**Loose objects.** The local conversion is written as loose objects. Run
`git gc --aggressive` on it to pack it.

**Memory grows with object count.** Two maps keyed by object hash live for
the whole run: about 2 GB at Linux kernel scale (~16M objects). Each object
is decoded twice, once to discover the reachable set and once to translate.

**Abbreviated hashes in messages are a linear scan** under
`--rewrite-messages`, fine up to about 100k commits.

## Output

Each step prints one line on stderr when it ends, marked `✓` or `✗`, with
the time it took. On a terminal the running step is shown in place with a
spinner, and `--progress` adds live object counts to it. The lines are
coloured unless `NO_COLOR` is set. Piped or redirected output gets the
outcome lines only, without control sequences. `--quiet` drops these lines
and keeps the summary below. Errors are still reported.

```
✓ Found 154 refs to convert on https://github.com/go-git/go-git.git, skipping 1,872 pull/merge-request refs (0.4s)
✓ Fetched 154 refs over protocol v2 (1.6s)
✓ Found 32,658 objects reachable from them (0.7s)
✓ Converted 32,658 objects to SHA256: 13,790 blobs, 14,162 trees, 4,706 commits, 0 annotated tags (4.5s)
✓ Wrote 154 refs: 54 branches, 100 tags (100 lightweight). HEAD → refs/heads/main
✓ Recorded the original SHA1 of 4,706 commits in refs/notes/sha1-origin (0.2s)
✓ Verified the converted repository (2.5s)
    ✓ config           extensions.objectformat = sha256
    ✓ HEAD             refs/heads/main
                       sha1    9dd271421a590a82245357b60786f783de67678d
                       sha256  db9f2ac621f043c7ac33b987b91193b7ee428236d5adbe696934e88c5a387ae0
    ✓ refs             154 / 154 resolve to objects
    ✓ git fsck --full  clean
    ✓ tips             154 / 154 convert back to their source SHA1
✓ Pushed 155 refs and 32,658 objects to entire://example.test/org/repo (8.4s)
```

A summary of what the run produced follows on stdout, or as JSON with
`--json`, where `head` holds HEAD's branch with its SHA1 and SHA256 tips:

```
source   https://github.com/go-git/go-git.git (protocol v2)
target   entire://example.test/org/repo
objects  13,790 blobs, 14,162 trees, 4,706 commits, 0 annotated tags
refs     154 converted: 54 branches, 100 tags (100 lightweight)
         155 pushed
HEAD     refs/heads/main
         sha1    9dd271421a590a82245357b60786f783de67678d
         sha256  db9f2ac621f043c7ac33b987b91193b7ee428236d5adbe696934e88c5a387ae0
notes    refs/notes/sha1-origin maps each commit to its SHA1: git notes --ref=sha1-origin show <sha256>
skipped  1,872 pull/merge-request refs (refs/pull/*, refs/pull-requests/*, refs/merge-requests/*). Pass --include-pull-refs to convert them.
```

Only annotated tags are objects, so a lightweight tag, a ref naming a
commit, shows up in the refs row but not in the objects row. `--json`
carries the same split in `refs`. The pushed count includes
`refs/notes/sha1-origin`. `--verbose` prints the
protocol detail of the fetch and the push, and turns off the in-place line.

## Verifying the Output

`--check` lists one line per check under the verification step and fails
the run on any failure. The refs count excludes the side outputs. fsck is
skipped when `git` is not on `PATH`. Results are also in `--json`'s
`checks`.

`--check` alone does not compare the result with the source.
`--verify-tips` does: it converts every converted ref tip back to SHA1 and
checks that it is the source tip. Each object is converted back from what
the SHA256 repository holds, the objects it names first, and the mapping
built during the conversion is not consulted. A tip therefore matches only
when its whole history converts back to the source byte for byte. It reads
every object once more, so on a large repository it takes about as long as
the conversion, and it holds one entry per object in memory, as the
conversion did. It implies `--check` and cannot be combined with
`--rewrite-messages`, whose rewritten objects no longer convert back.

It converts back with the same code that converted, so it catches objects
that were stored, mapped or pointed at wrongly, but not a fault that code
makes the same way in both directions. The second check below relies on
git alone, so it is the independent one. git-sync's end-to-end tests run
it.

Two manual checks cover the same ground, and the second relies on git
alone.

**Every source ref points at the right object.** Map each converted ref
back through the `--write-mapping` file and diff it with the source:

```bash
git ls-remote --refs <source-url> 'refs/heads/*' 'refs/tags/*' |
  LC_ALL=C sort -k2 > source.refs
git -C out.git for-each-ref --format='%(objectname) %(refname)' \
  refs/heads refs/tags | LC_ALL=C sort -k2 > converted.refs
awk 'NR == FNR { if ($0 !~ /^#/) sha1[$2] = $1; next } { print sha1[$1], $2 }' \
  mapping.tsv converted.refs | diff -u source.refs -
```

**Every object converts back.** Copy the objects into a repository where
git records the SHA1 form of everything it writes, then compare with the
mapping. Git converts an object only once the objects it names are
present, hence the retry loop. Any output line is a failure:

```bash
git init -q --bare --object-format=sha256 roundtrip.git
git -C roundtrip.git config extensions.compatObjectFormat sha1
pending=$(git -C out.git cat-file --batch-all-objects \
  --batch-check='%(objectname) %(objecttype)')
while [ -n "$pending" ]; do
  retry=$(echo "$pending" | while read -r oid type; do
    git -C out.git cat-file "$type" "$oid" |
      git -C roundtrip.git hash-object -w -t "$type" --stdin >/dev/null 2>&1 ||
      echo "$oid $type"
  done)
  [ "$retry" = "$pending" ] && { echo "cannot convert: $retry"; break; }
  pending=$retry
done
grep -v '^#' mapping.tsv | while read -r sha1 sha256; do
  [ "$(git -C roundtrip.git rev-parse --output-object-format=sha1 "$sha256")" = "$sha1" ] ||
    echo "$sha256 does not convert back to $sha1"
done
```

A mismatch means the repository was converted with `--rewrite-messages` or
by a version that stripped signatures. `mise run test:convert-sha256` runs
both checks, end to end, against a pushed conversion.

## Keeping the SHA1 Repository as a Reference

After the cutover, the SHA1 repository can follow the SHA256 one as a
read-only reference. Make the SHA256 repository the one people push to,
let only the git-sync identity write to the SHA1 one, and run an ordinary
`sync`:

```bash
git-sync sync --branch main --tags \
  https://git.example/new-sha256-repo.git \
  https://github.com/source-org/source-repo.git
```

git-sync sees a SHA256 source and a SHA1 target and translates objects as
git does for `extensions.compatObjectFormat`, so the SHA1 side gets the
commits a developer would have made there directly.

**Pre-cutover history keeps its original hashes.** Output of the current
converter converts back on its own. For older conversions, or ones made
with `--rewrite-messages`, git-sync uses `refs/notes/sha1-origin` from the
SHA256 repository, so push that ref with it. The target must therefore be
the repository the SHA256 one was converted from: before pushing, and in a
plan or dry run, git-sync offers the target the pre-cutover commits the new
history builds on, as haves, and stops naming any it does not acknowledge.
Where an older conversion normalized tree modes (such as `100011` to
`100644`), git-sync pushes the SHA1 translation of the affected trees.

**Notes are checked before new commits build on them.** Anyone who can
push `refs/notes/sha1-origin` could otherwise make new SHA1 commits extend
any commit the SHA1 repository holds, or make a stale branch look up to
date or a diverged one look like a fast-forward. Each noted commit that new
history builds on, a gitlink included, and each commit a note names as
the source of a SHA1 branch tip, must convert back to the SHA1 commit
its note names, or the sync fails. A note on an object other than a commit
is ignored. Commits from a `convert-sha256` before v0.11.0, or made with
`--rewrite-messages`, do not convert back. For those repositories pass
`--trust-origin-notes`, and let only trusted identities push the notes
ref. A note in `refs/notes/sha256-origin` that does not convert back is
ignored, and its commit is translated again.

**What it writes is recorded.** `refs/notes/sha256-origin` on the SHA1
repository maps each commit git-sync wrote to its SHA256 origin, so nothing
is translated twice. The ref is one parentless commit that each sync
replaces, so the SHA1 repository must allow non-fast-forward updates to
`refs/notes/*`.

**`--atomic` lands refs and notes together** in one atomic push, ignoring
`--target-max-ref-updates`. Without it, the server may take a branch but
refuse its notes, or the reverse. The next sync repairs either case.
`--atomic` fails up front when the server lacks atomic push support.

**Tags are immutable.** Tags the SHA1 repository already has are left
alone, history unfetched. New tags are translated. `--retranslate-tags`
writes notes for existing tags whose notes push failed, without moving the
tags; use it for repair runs only, as it translates every tag's history.

**A direct write to the SHA1 repository blocks the sync.** A branch there
that is not a translation of a SHA256 commit, or not an ancestor of the new
tip, fails the run. Force flags and best-effort runs are not supported.

Translation details:

- Commits keep `gpgsig` and `gpgsig-sha256`. A tag's SHA256 body signature
  moves into a `gpgsig-sha256` header, and a `gpgsig` header becomes its
  body signature. `git verify-commit` on the SHA1 side needs a `gpgsig`
  signature, which git writes for commits made with
  `extensions.compatObjectFormat = sha1`.
- Hashes in messages are copied unchanged.
- `--copy-commit-header` and `--translate-commit-header` accept the
  commit headers git does not convert, as for `convert-sha256`. Give them
  the lists the conversion was given. A sync refuses other lists when the
  notes record them. Releases before this one recorded none.
- Submodule gitlinks fail the sync.
- `refs/tags/converted/*` attestation tags are never synced.

Limits: only `sync` of branches and tags is supported. `replicate`,
`bootstrap`, `--prune`, `--all-refs` and force flags are refused. Each run
fetches the full history of the synced refs into memory, bounded by
`--materialized-max-objects`, and of `refs/notes/sha256-origin` from the
target. The push sends only what the SHA1 repository lacks.

## Implementation Notes

Translation is a memoized recursive DFS over tree, parent, tag-target and
message-reference edges, so every hash an object names is mapped before the
object is encoded. An `inProgress` set turns an impossible cycle into an
error rather than a stack overflow.

Objects are built with the target store's `NewEncodedObject`, which binds
the SHA256 hasher, so the returned hash and the loose-object path are both
SHA256. A unit test re-hashes every loose object against its filename to
catch a regression (go-git `v6.0.0-alpha.3` hardcoded SHA1 in its object
writer).

The push uses git-sync's own receive-pack client. The first request carries
a pack of every object with the default branch, and the remaining refs
follow as ref-only updates, batched by the default ref-update limit.
