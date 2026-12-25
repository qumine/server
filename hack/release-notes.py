"""Summarize first-parent squash titles for a reviewed stable tag."""
import os
import re
import subprocess


def git(*args):
    return subprocess.check_output(["git", *args], text=True).splitlines()


def version(tag):
    return tuple(map(int, tag[1:].split(".")))


tag = os.environ["GITHUB_REF_NAME"]
repo = "https://github.com/qumine/server"
# A signed tag may only have been rehearsed. Its changes still need to
# appear in the next published release.
published = subprocess.check_output([
    "gh", "api", "--paginate", "repos/qumine/server/releases?per_page=100",
    "--jq", ".[] | select(.draft == false and .prerelease == false) | .tag_name",
], text=True).splitlines()
ancestors = set(git("tag", "--merged", "HEAD", "--list", "v*"))
older = [t for t in published if t in ancestors
         and re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", t) and version(t) < version(tag)]
previous = max(older, key=version, default=None)
groups = {name: [] for name in ("Breaking changes", "Security", "Features", "Fixes",
                                "Performance", "Documentation", "Maintenance")}
categories = {"feat": "Features", "fix": "Fixes", "perf": "Performance", "docs": "Documentation"}
for line in git("log", "--first-parent", "--format=%h %s", f"{previous}..HEAD" if previous else "HEAD"):
    sha, _, subject = line.partition(" ")
    match = re.fullmatch(r"([a-z]+)(?:\(([^)]+)\))?(!?): (.+)", subject)
    kind, scope, breaking, title = match.groups() if match else ("", None, "", subject)
    category = categories.get(kind, "Maintenance")
    if kind == "security" or scope == "security":
        category = "Security"
    if breaking:
        category = "Breaking changes"
    prefix = f"**{scope}** · " if scope else ""
    groups[category].append(f"* {prefix}{title} ({sha})")

print("[Install](https://server.qumine.io/docs/) · [Upgrade](https://server.qumine.io/docs/compatibility/) · "
      "[Verify](https://server.qumine.io/docs/releases/#verify-delivery) · "
      f"[Changelog]({repo}/blob/{tag}/CHANGELOG.md)")
for heading, changes in groups.items():
    if changes:
        print(f"\n### {heading}\n")
        print(*changes, sep="\n")
if previous:
    print(f"\n[Full comparison]({repo}/compare/{previous}...{tag})")
