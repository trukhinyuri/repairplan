# Contributing

Questions, bug reports and pull requests are welcome. The most useful thing you can send is a history that surprised you: a failure that a policy handled badly. You can change the node names.

You need Go 1.27. Everything else is optional.

```bash
go test ./...                 # a few seconds
web/build.sh                  # the browser page, in site/
```

To compare the controller with the replay on a real API server with 1,000 simulated nodes, you also need `kwokctl` and `kubectl`:

```bash
hack/lab.sh up
go test -tags lab ./internal/lab    # a few minutes
hack/lab.sh down
```

- A test checks the reports quoted in the documentation. If you change the output, run `go test ./cmd/repairplan -update` and copy the new text into the page that quotes it.
- `go run ./tools/genexamples` rewrites the simulated histories. `go run ./tools/chart` redraws the chart in the README.
- If you change how the replay decides, make the same change in the controller. `go test ./internal/controller` compares them on random histories.

## Release

Push a signed tag, first a candidate such as `v0.2.0-rc.1` and then `v0.2.0`. The workflow builds the binaries and the image, attests them, and publishes the release last. Then check that `install.yaml` works in a test cluster without a login.
