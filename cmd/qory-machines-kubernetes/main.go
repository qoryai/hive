// Command qory-machines-kubernetes is the Kubernetes machine adapter: the provisioner
// runs it as
//
//	qory-machines-kubernetes <command> --settings FILE
//
// to make, list, read and delete pods, one for each run, as machines/v1 of the
// integrations contracts states the protocol. FILE is the adapter's settings file
// kubernetes.json.
package main

import (
	"context"
	"os"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/hive/internal/kubernetes"
)

func main() {
	os.Exit(adapterio.Serve(context.Background(), os.Args[1:], os.Stdin, os.Stdout, kubernetes.New(os.Stderr)))
}
