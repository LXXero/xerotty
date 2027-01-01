package guimcp

import "net"

// ServeConn serves one connection without a listener.
func (s *Server) ServeConn(c net.Conn) { s.serve(c) }
