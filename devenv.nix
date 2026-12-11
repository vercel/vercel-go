{ ... }:

{
  languages.go.enable = true;

  enterTest = ''
    set -eu
    unformatted=$(gofmt -l blob functions oidc schedules)
    if [ -n "$unformatted" ]; then
      printf 'Run gofmt on:\n%s\n' "$unformatted"
      exit 1
    fi
    go vet ./...
    go test -race ./...
  '';
}
