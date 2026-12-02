// Command oakestra-cni attaches containers to the Oakestra overlay. It
// translates CNI ADD and DEL requests into calls to the local NetManager
// daemon.
package main

import (
	"NetManager/cmd/oakestra-cni/internal/parser"
	"NetManager/model"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
)

const specVersion = "1.0.0"

func main() {
	skel.PluginMainFuncs(skel.CNIFuncs{
		Add: cmdAdd,
		Del: cmdDel,
		// TODO: Implement check and other CNI functions at some point
		Check: func(*skel.CmdArgs) error {
			return types.NewError(types.ErrUnsupportedField, "oakestra-cni does not implement CHECK", "set disableCheck in the network list")
		},
	}, version.PluginSupports(specVersion), "oakestra-cni: attach containers to the local Oakestra overlay")
}

func cmdAdd(args *skel.CmdArgs) error {
	command, err := parser.ParseAdd(args)
	if err != nil {
		return err
	}

	var attachment model.AttachResult
	if err := post(command.SocketPath, "/container/attach", command.Request, &attachment); err != nil {
		return err
	}
	result, err := attachmentResult(attachment, command.Request.Key.IfName, command.Request.NetNSPath, command.DNS)
	if err != nil {
		return err
	}
	return types.PrintResult(result, command.CNIVersion)
}

func cmdDel(args *skel.CmdArgs) error {
	command, err := parser.ParseDel(args)
	if err != nil {
		return err
	}
	return post(command.SocketPath, "/container/detach", command.Request, nil)
}
