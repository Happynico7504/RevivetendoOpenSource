package nex_datastore

import (
	"github.com/PretendoNetwork/nintendo-badge-arcade-secure/database"
	"github.com/PretendoNetwork/nintendo-badge-arcade-secure/globals"

	"github.com/PretendoNetwork/nex-go"
	"github.com/PretendoNetwork/nex-protocols-go/datastore"
)

func GetPersistenceInfo(err error, client *nex.Client, callID uint32, ownerID uint32, persistenceSlotID uint16) {
	dataID := database.GetDataStorePersistenceInfo(ownerID, persistenceSlotID)

	// A first-time player has no row yet. The real client's recovery path for
	// a NotFound error here (fall back to GetMetaByOwnerID + PostMetaBinary to
	// create one) is unreliable - some launches hang/crash waiting on it (see
	// feedback_nintendo_client_assumes_server_placeholders). Create the row
	// ourselves and answer as if it already existed, using the PID as the
	// data ID (same convention PostMetaBinary already uses), so a first
	// launch never has to take that path at all.
	if dataID == 0 {
		database.PostUserPlayInfo(ownerID, ownerID, persistenceSlotID)
		dataID = ownerID
	}

	rmcResponse := nex.NewRMCResponse(datastore.ProtocolID, callID)

	pPersistenceInfo := datastore.NewDataStorePersistenceInfo()
	pPersistenceInfo.OwnerID = ownerID
	pPersistenceInfo.PersistenceSlotID = persistenceSlotID
	pPersistenceInfo.DataID = uint64(dataID)

	rmcResponseStream := nex.NewStreamOut(globals.NEXServer)

	rmcResponseStream.WriteStructure(pPersistenceInfo)

	rmcResponseBody := rmcResponseStream.Bytes()

	rmcResponse.SetSuccess(datastore.MethodGetPersistenceInfo, rmcResponseBody)

	rmcResponseBytes := rmcResponse.Bytes()

	responsePacket, _ := nex.NewPacketV1(client, nil)

	responsePacket.SetVersion(1)
	responsePacket.SetSource(0xA1)
	responsePacket.SetDestination(0xAF)
	responsePacket.SetType(nex.DataPacket)
	responsePacket.SetPayload(rmcResponseBytes)

	responsePacket.AddFlag(nex.FlagNeedsAck)
	responsePacket.AddFlag(nex.FlagReliable)

	globals.NEXServer.Send(responsePacket)
}
