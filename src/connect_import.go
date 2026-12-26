//go:build wasip1 && devinstall

package main

//go:wasmimport ut payment_connect
func paymentConnect(pPtr, pLen, oPtr, oLen, rPtr, rLen, dstPtr, dstCap uint32) int32
