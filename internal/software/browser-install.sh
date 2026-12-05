#!/usr/bin/env bash
set -euo pipefail

[[ "$EUID" == 0 ]] || { echo "Run the shared browser installer as root" >&2; exit 1; }
umask 022
case "$(uname -m)" in
    x86_64|aarch64|arm64) ;;
    *) echo "Unsupported browser architecture" >&2; exit 1 ;;
esac
node -e 'if (+process.versions.node.split(".")[0] < 24) { console.error("Node.js 24 LTS or newer is required"); process.exit(1); }'

base=/opt/open-go-panel/browser
profile=/etc/profile.d/open-go-panel-browser.sh
for dir in /opt/open-go-panel "$base"; do
    [[ ! -L "$dir" ]] || { echo "Unexpected symlink: $dir" >&2; exit 1; }
    install -d -o root -g root -m 0755 "$dir"
done
# Refuse to overwrite unrelated commands or shell configuration.
check_link() {
    local link="$1" target="$2"
    if [[ -e "$link" || -L "$link" ]]; then
        [[ -L "$link" && "$(readlink "$link")" == "$target" ]] ||
            { echo "Existing unmanaged path: $link" >&2; exit 1; }
    fi
}
check_link /usr/local/bin/chromium "$base/current/chromium"
check_link /usr/local/bin/puppeteer "$base/current/node_modules/.bin/puppeteer"
if [[ -e "$profile" || -L "$profile" ]]; then
    [[ -f "$profile" && ! -L "$profile" ]] &&
        grep -qx '# Managed by Open Go Panel: shared browser' "$profile" ||
        { echo "Existing unmanaged path: $profile" >&2; exit 1; }
fi

old=
if [[ -e "$base/current" || -L "$base/current" ]]; then
    [[ -L "$base/current" ]] || { echo "Unmanaged browser current path" >&2; exit 1; }
    old=$(readlink -f "$base/current")
    [[ "$old" == "$base"/.runtime-* && -d "$old" ]] ||
        { echo "Unexpected current browser target" >&2; exit 1; }
fi
in_use() {
    local dir="$1" exe target
    for exe in /proc/[0-9]*/exe; do
        target=$(readlink "$exe" 2>/dev/null || true)
        if [[ "$target" == "$dir/"* ]]; then return 0; fi
    done
    return 1
}
if [[ -n "$old" ]] && in_use "$old"; then
    echo "Close active shared browser processes before updating" >&2
    exit 1
fi

stage=$(mktemp -d "$base/.runtime-XXXXXXXX")
newlink="$base/.current-new-$$"
profiletmp=
apparmortmp=
smoke=
published=false
cleanup() {
    rm -f -- "$newlink"
    if [[ -n "$profiletmp" ]]; then rm -f -- "$profiletmp"; fi
    if [[ -n "$apparmortmp" ]]; then rm -f -- "$apparmortmp"; fi
    if [[ -n "$smoke" ]]; then rm -rf -- "$smoke"; fi
    if [[ "$published" == false ]]; then rm -rf -- "$stage"; fi
}
trap cleanup EXIT
cd "$stage"
export DEBIAN_FRONTEND=noninteractive
export npm_config_cache="$stage/.npm-cache"
# Ignore caller-specific configuration and only download the matching full
# browser. Puppeteer's explicit install command uses its pinned revision.
for key in $(compgen -v PUPPETEER_ || true); do unset "$key"; done
export PUPPETEER_CACHE_DIR="$stage/cache"
export PUPPETEER_SKIP_DOWNLOAD=true
npm install --engine-strict --ignore-scripts --no-audit --no-fund --save-exact puppeteer@latest
unset PUPPETEER_SKIP_DOWNLOAD
apt-get update
"$stage/node_modules/.bin/puppeteer" browsers install chrome --install-deps --retry 2
chrome=$(node --input-type=module -e 'import puppeteer from "puppeteer"; console.log(await puppeteer.executablePath());')
[[ "$chrome" == "$stage/cache/"* && -x "$chrome" ]] ||
    { echo "Expected a browser in the managed cache" >&2; exit 1; }
ln -s "${chrome#"$stage/"}" "$stage/chromium"
cat > "$stage/puppeteer.mjs" <<'JS'
export { default } from 'puppeteer';
export * from 'puppeteer';
JS
"$stage/chromium" --version
rm -rf -- "$npm_config_cache"
chmod -R a+rX,go-w "$stage"
# Ubuntu 24.04+ may restrict unprivileged user namespaces. Like the
# distro's Chrome profile, allow them only for the root-owned managed
# executable, not for arbitrary paths or users' downloaded copies.
if [[ -r /proc/sys/kernel/apparmor_restrict_unprivileged_userns &&
      "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns)" == 1 ]]; then
    command -v apparmor_parser >/dev/null ||
        { echo "AppArmor parser is required for the Chromium sandbox" >&2; exit 1; }
    aa=/etc/apparmor.d/ogp-shared-chromium
    if [[ -e "$aa" || -L "$aa" ]]; then
        [[ -f "$aa" && ! -L "$aa" ]] &&
            grep -qx '# Managed by Open Go Panel: shared browser sandbox' "$aa" ||
            { echo "Existing unmanaged path: $aa" >&2; exit 1; }
    fi
    apparmortmp=$(mktemp /etc/apparmor.d/.ogp-chromium-XXXXXXXX)
    cat > "$apparmortmp" <<'APPARMOR'
# Managed by Open Go Panel: shared browser sandbox
abi <abi/4.0>,
include <tunables/global>
profile ogp-shared-chromium /opt/open-go-panel/browser/.runtime-*/cache/chrome/*/chrome-linux*/chrome flags=(unconfined) {
    userns,
}
APPARMOR
    chmod 0644 "$apparmortmp"
    apparmor_parser -r "$apparmortmp"
    mv -T "$apparmortmp" "$aa"
    apparmortmp=
fi

# Prove that the staged browser launches under an ordinary account using
# Puppeteer, with a private writable profile and its normal sandbox.
smoke=$(mktemp -d /tmp/ogp-browser-smoke-XXXXXXXX)
chown nobody:"$(id -gn nobody)" "$smoke"
cat > "$stage/.smoke.mjs" <<'JS'
import puppeteer from './puppeteer.mjs';
const browser = await puppeteer.launch({
    executablePath: process.env.PUPPETEER_EXECUTABLE_PATH,
    headless: true,
    userDataDir: process.env.HOME + '/profile',
    timeout: 30000,
});
try {
    const page = await browser.newPage();
    await page.setContent('<title>OGP browser OK</title>');
    if (await page.title() !== 'OGP browser OK') throw new Error('browser smoke test failed');
} finally {
    await browser.close();
}
JS
timeout -k 5s 45s runuser -u nobody -- env HOME="$smoke" \
    XDG_CONFIG_HOME="$smoke/config" XDG_CACHE_HOME="$smoke/cache" \
    PUPPETEER_EXECUTABLE_PATH="$stage/chromium" \
    "$(command -v node)" "$stage/.smoke.mjs"
rm -f -- "$stage/.smoke.mjs"
rm -rf -- "$smoke"
smoke=

# Login shells (including MCP terminals) automatically reuse the shared browser.
# Explicit project overrides remain possible.
profiletmp=$(mktemp /etc/profile.d/.ogp-browser-XXXXXXXX)
cat > "$profiletmp" <<'PROFILE'
# Managed by Open Go Panel: shared browser
if [ -x /opt/open-go-panel/browser/current/chromium ]; then
    export PUPPETEER_EXECUTABLE_PATH="${PUPPETEER_EXECUTABLE_PATH:-/usr/local/bin/chromium}"
    export PUPPETEER_CACHE_DIR="${PUPPETEER_CACHE_DIR:-/opt/open-go-panel/browser/current/cache}"
    export PUPPETEER_SKIP_DOWNLOAD="${PUPPETEER_SKIP_DOWNLOAD:-true}"
    case ":${NODE_PATH:-}:" in
        *:/opt/open-go-panel/browser/current/node_modules:*) ;;
        *) export NODE_PATH="/opt/open-go-panel/browser/current/node_modules${NODE_PATH:+:$NODE_PATH}" ;;
    esac
fi
PROFILE
chmod 0644 "$profiletmp"
mv -T "$profiletmp" "$profile"
profiletmp=
ln -sfn "$base/current/chromium" /usr/local/bin/chromium
ln -sfn "$base/current/node_modules/.bin/puppeteer" /usr/local/bin/puppeteer
if [[ -n "$old" ]] && in_use "$old"; then
    echo "Shared browser started during update; close it and retry" >&2
    exit 1
fi
ln -s "${stage##*/}" "$newlink"
mv -Tf "$newlink" "$base/current"
published=true
# Remove only unused generations created by this installer, never user caches.
for dir in "$base"/.runtime-*; do
    [[ "$dir" != "$stage" && -d "$dir" && ! -L "$dir" ]] || continue
    if ! in_use "$dir"; then rm -rf -- "$dir"; fi
done
echo "Shared browser installed: $("$base/current/chromium" --version)"
