package odx_test

import (
	"fmt"

	"github.com/tomrford/gocan/odx"
)

func ExampleParseFiles() {
	doc, err := odx.ParseFiles(
		"testdata/ecu/can_params.odx-cs",
		"testdata/ecu/uds_can.odx-c",
		"testdata/ecu/protocol.odx-d",
		"testdata/ecu/base.odx-d",
		"testdata/ecu/variant.odx-d",
	)
	if err != nil {
		panic(err)
	}
	db, err := doc.Select("Inverter_HV")
	if err != nil {
		panic(err)
	}
	fmt.Printf("Layer: %s (ReqID=0x%X RespID=0x%X)\n", db.Layer.ShortName, *db.CAN.PhysRequestID, *db.CAN.PhysResponseID)

	did, ok := db.DIDByIdentifier(0xf190)
	if !ok {
		panic("VIN DID missing")
	}
	values, err := did.Read[0].PositiveResponses[0].Record.Decode([]byte("WBA1234567890ABCD"))
	if err != nil {
		panic(err)
	}
	fmt.Println("VIN:", values["VIN"])
	// Output:
	// Layer: Inverter_HV (ReqID=0x7E0 RespID=0x7E8)
	// VIN: WBA1234567890ABCD
}
