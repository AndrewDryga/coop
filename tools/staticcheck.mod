module github.com/AndrewDryga/coop/tools/staticcheck

go 1.27

// This alternate module pins the gate's analyzers, Staticcheck and deadcode, and
// the Go importer Staticcheck reads export data with (make install-staticcheck,
// make install-deadcode, and this repository's .agent/Dockerfile). It does not
// affect Coop's dependencies.
require (
	github.com/BurntSushi/toml v1.6.0 // indirect
	golang.org/x/exp/typeparams v0.0.0-20261201173642-769317750722 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/telemetry v0.0.0-20261116191925-e77a43154acb // indirect
	golang.org/x/tools v0.53.0 // indirect
	honnef.co/go/tools v0.8.2 // indirect
)

tool (
	golang.org/x/tools/cmd/deadcode
	honnef.co/go/tools/cmd/staticcheck
)
