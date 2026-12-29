set -eu
export CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off GOENV=off GOCACHE=/work/cache GOPATH=/work/gopath
export GOPROXY=file:///deps GOSUMDB=sum.golang.org
cd /input
mkdir /work/out
# The supervisor supplies a validated package path as one argument.
go build -buildvcs=false -mod=readonly -trimpath -o /work/out/server "$1" >&2
test -x /work/out/server
cd /work/out
tar cf - server
