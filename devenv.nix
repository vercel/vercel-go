{ ... }:

{
  languages.go.enable = true;

  enterTest = ''
    set -eu
    unformatted=$(gofmt -l blob functions cache globalconfig oidc schedules)
    if [ -n "$unformatted" ]; then
      printf 'Run gofmt on:\n%s\n' "$unformatted"
      exit 1
    fi
    for module in blob functions cache globalconfig oidc schedules; do
      (cd "$module" && go vet ./... && go test -race ./...)
    done
  '';
}
