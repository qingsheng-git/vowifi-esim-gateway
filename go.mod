module esim-smsd

go 1.26.3

require (
	github.com/ElMostafaIdrassi/goscard v1.0.0
	github.com/damonto/ims-go v0.0.0
	github.com/damonto/wwan-go v0.1.1-0.20261227145225-4fa5e8820869
)

require (
	github.com/damonto/ts43-go v0.1.6 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)

replace github.com/damonto/ims-go => ./.deps/ims-go
