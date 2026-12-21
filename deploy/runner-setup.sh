# Runs on the runner host, over ssh, to set up a repo's runner. add-repo
# embeds it and sends it as `bash -c`. Arguments: repo name, owner/repo,
# registration token, runner name, label, version. If anything fails before
# the runner is registered, its folder is removed, so running add-repo again
# starts clean.
set -euo pipefail
name=$1 repo=$2 token=$3 runner=$4 label=$5 ver=$6
d=$HOME/actions-runner-$name
if [ -e "$d" ]; then
  echo "$d already exists. Ask the owner to look at it."; exit 1
fi
fail() { echo "$1"; cd "$HOME"; rm -rf "$d"; exit 1; }
mkdir "$d" && cd "$d"
# Reuse another runner's download if there is one: the runner updates
# itself, so its version doesn't matter.
tgz=$(ls "$HOME"/actions-runner-*/actions-runner-linux-x64-*.tar.gz 2>/dev/null | head -1 || true)
if [ -z "$tgz" ]; then
  # Saved under a .part name first, so a cut-off download is never reused.
  curl -sSfLo dl.part "https://github.com/actions/runner/releases/download/v$ver/actions-runner-linux-x64-$ver.tar.gz" \
    || fail "Couldn't download the runner. Check the machine's internet, then run add-repo again (go run ./deploy add-repo)."
  tgz=$d/actions-runner-linux-x64-$ver.tar.gz
  mv dl.part "$tgz"
fi
tar xzf "$tgz" \
  || fail "Couldn't unpack $tgz. It may be damaged: delete it, then run add-repo again (go run ./deploy add-repo)."
./config.sh --unattended --url "https://github.com/$repo" --token "$token" --name "$runner" --labels "$label" \
  || fail "Couldn't register the runner with GitHub. Run add-repo again (go run ./deploy add-repo); if it fails twice, ask the owner."
sudo ./svc.sh install
sudo ./svc.sh start
