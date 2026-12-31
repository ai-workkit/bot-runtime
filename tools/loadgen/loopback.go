package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
)

// checkHost는 루프백 IP만 받는다. localhost 같은 이름은 해석한 결과가 바뀔 수 있어 받지 않는다.
func checkHost(host string) error {
	if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
		return fmt.Errorf("루프백 IP(127.0.0.1, ::1)가 아님: %q", host)
	}
	return nil
}

func checkAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	return checkHost(host)
}

func checkURL(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	if u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return errors.New("http://<루프백 IP>:<포트> 형식이 아님")
	}
	return checkHost(u.Hostname())
}
