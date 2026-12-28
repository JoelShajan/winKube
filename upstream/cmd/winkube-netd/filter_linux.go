package main

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"github.com/JoelShajan/winKube/internal/network"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

func init() { applyFilter = replacePolicy }

// This binary runs only in the selected Pod's private network namespace.
// Replace our table atomically. Leave Docker NAT and all other tables alone.
func replacePolicy(p network.Policy) error {
	conn, err := nftables.New()
	if err != nil {
		return err
	}
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyIPv4)
	if err != nil {
		return err
	}
	for _, old := range tables {
		if old.Name == "winkube" {
			conn.DelTable(old)
		}
	}
	if p.Isolated() {
		table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: "winkube"})
		if p.Ingress.Isolated {
			if err := chainRules(conn, table, p.Ingress, true); err != nil {
				return err
			}
		}
		if p.Egress.Isolated {
			if err := chainRules(conn, table, p.Egress, false); err != nil {
				return err
			}
		}
	}
	return conn.Flush()
}

func word(n uint32) []byte { return binary.NativeEndian.AppendUint32(nil, n) }
func port(n int32) []byte  { return binary.BigEndian.AppendUint16(nil, uint16(n)) }
func accept() expr.Any     { return &expr.Verdict{Kind: expr.VerdictAccept} }

// An ingress rule identifies the peer by the IPv4 source at byte 12.
// An egress rule uses the destination at byte 16.
func chainRules(conn *nftables.Conn, t *nftables.Table, d network.Direction, ingress bool) error {
	name, hook, offset := "egress", nftables.ChainHookOutput, uint32(16)
	if ingress {
		name, hook, offset = "ingress", nftables.ChainHookInput, 12
	}
	drop := nftables.ChainPolicyDrop
	// Inspect outbound DNS before the embedded resolver translates its port.
	chain := conn.AddChain(&nftables.Chain{Name: name, Table: t, Type: nftables.ChainTypeFilter, Hooknum: hook, Priority: nftables.ChainPriorityRef(-150), Policy: &drop})
	add := func(ops ...expr.Any) {
		conn.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: append(ops, accept())})
	}
	add(&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: word(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED), Xor: word(0)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: word(0)})
	for _, rule := range append([]network.Rule{{CIDR: "127.0.0.1/32"}}, d.Allow...) {
		ops, err := matchRule(rule, offset)
		if err != nil {
			return err
		}
		add(ops...)
	}
	return nil
}

func matchRule(rule network.Rule, offset uint32) ([]expr.Any, error) {
	var ops []expr.Any
	prefix := func(raw string, op expr.CmpOp) error {
		p, err := netip.ParsePrefix(raw)
		if err != nil || !p.Addr().Is4() {
			return errors.New("invalid IPv4 policy prefix")
		}
		mask := ^uint32(0) << (32 - p.Bits())
		ops = append(ops,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binary.BigEndian.AppendUint32(nil, mask), Xor: word(0)},
			&expr.Cmp{Op: op, Register: 1, Data: p.Masked().Addr().AsSlice()})
		return nil
	}
	if rule.CIDR != "" {
		if err := prefix(rule.CIDR, expr.CmpOpEq); err != nil {
			return nil, err
		}
	}
	for _, exception := range rule.Except {
		if err := prefix(exception, expr.CmpOpNeq); err != nil {
			return nil, err
		}
	}
	if rule.Protocol != "" {
		proto, ok := map[string]byte{"tcp": unix.IPPROTO_TCP, "udp": unix.IPPROTO_UDP}[rule.Protocol]
		if !ok {
			return nil, errors.New("unknown policy protocol")
		}
		ops = append(ops, &expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, &expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: []byte{proto}})
	}
	if rule.First != 0 {
		if rule.Protocol == "" || rule.First < 1 || rule.Last < rule.First || rule.Last > 65535 {
			return nil, errors.New("invalid policy port")
		}
		ops = append(ops, &expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2})
		if rule.First == rule.Last {
			ops = append(ops, &expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: port(rule.First)})
		} else {
			ops = append(ops, &expr.Cmp{Register: 1, Op: expr.CmpOpGte, Data: port(rule.First)}, &expr.Cmp{Register: 1, Op: expr.CmpOpLte, Data: port(rule.Last)})
		}
	}
	return ops, nil
}
