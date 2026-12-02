package env

import (
	"errors"
	"syscall"

	"github.com/vishvananda/netlink"
)

func deleteContainerVeth(name string) error {
	link, err := netlink.LinkByName(name)
	if err == nil {
		err = netlink.LinkDel(link)
	}
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) || errors.Is(err, syscall.ENODEV) {
		// The namespace may already be gone and have taken both ends with it.
		return nil
	}
	return err
}
