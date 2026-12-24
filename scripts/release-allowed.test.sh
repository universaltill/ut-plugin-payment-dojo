#!/usr/bin/env bash
# While RELEASE_HOLD exists: no tag, no GitHub release, no upload.
set -uo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
say() { if [ "$2" = y ]; then echo "ok   [$1]"; else echo "FAIL [$1]"; fail=1; fi; }
mkdir -p "$tmp/scripts"; cp scripts/release-allowed.sh scripts/publish.sh manifest.json "$tmp" 2>/dev/null
cp scripts/release-allowed.sh scripts/publish.sh "$tmp/scripts/"
"$tmp/scripts/release-allowed.sh" >/dev/null 2>&1 && r=y || r=n; say "no hold file: allowed" $r
echo "why" > "$tmp/RELEASE_HOLD"
"$tmp/scripts/release-allowed.sh" >/dev/null 2>&1 && r=n || r=y; say "hold file: refused" $r
out=$(MARKETPLACE_BASE_URL=http://127.0.0.1:9 MARKETPLACE_UPLOAD_TOKEN=made-up "$tmp/scripts/publish.sh" 2>&1) && r=n || r=y
grep -q "on hold" <<<"$out" || r=n; say "publish.sh refuses before it uploads" $r
# The workflows themselves: exact steps, and the hold step run for real.
ruby -ryaml - "$tmp" <<'RB' && r=y || r=n
tmp = ARGV[0]
def steps(f)
  YAML.load_file(".github/workflows/#{f}.yml")["jobs"].values.flat_map { |j| abort("FAIL: #{f}: job continue-on-error") if j["continue-on-error"]; j["steps"] }
end
def must(ok, why)
  abort("FAIL: #{why}") unless ok
end
at = steps("auto-tag-release")
hi = at.index { |s| s["id"] == "hold" } or abort("FAIL: no hold step")
hold = at[hi]
must(hold["if"].nil? && hold["continue-on-error"].nil?, "the hold step always runs and fails nothing")
must hold["run"].strip == 'if scripts/release-allowed.sh; then echo "allowed=true" >> "$GITHUB_OUTPUT"; else echo "allowed=false" >> "$GITHUB_OUTPUT"; fi', "hold step text"
{ true => "allowed=false", false => "allowed=true" }.each do |held, want|
  out = "#{tmp}/out"; File.write(out, "")
  File.write("#{tmp}/RELEASE_HOLD", "why") if held
  File.delete("#{tmp}/RELEASE_HOLD") if !held && File.exist?("#{tmp}/RELEASE_HOLD")
  system({ "GITHUB_OUTPUT" => out }, "bash", "-c", hold["run"], chdir: tmp, out: File::NULL, err: File::NULL)
  must File.read(out).strip == want, "hold step with#{held ? "" : "out"} RELEASE_HOLD wrote #{File.read(out).strip.inspect}"
end
tag = at.index { |s| s["id"] == "tag" } or abort("FAIL: no tag step")
must tag > hi && at[tag]["if"] == "steps.hold.outputs.allowed == 'true'", "the tag step waits for the hold step"
at[(hi + 1)..].each { |s| must s["if"].to_s =~ /\Asteps\.(hold\.outputs\.allowed|tag\.outputs\.created) == 'true'\z/, "#{s["name"]} runs without the hold" }
rel = steps("release")
ri = rel.index { |s| s["run"].to_s.strip == "scripts/release-allowed.sh" } or abort("FAIL: no hold step in release.yml")
must rel[ri]["continue-on-error"].nil?, "release.yml hold step may not fail softly"
must rel[ri]["if"] == "startsWith(github.ref, 'refs/tags/v') || github.event_name == 'push' || inputs.publish", "release.yml hold condition"
rel.each_with_index do |s, i|
  next unless s["run"].to_s =~ /gh release create|scripts\/publish\.sh|scripts\/approve\.sh/
  must i > ri, "#{s["name"]} runs before the hold step"
end
RB
say "both workflows ask before they tag, release or upload" $r
exit $fail
