package importer

import planted "example.com/planted/hooks"

type own struct{ OtherOwner string }

func writes(hooks own) *string {
	planted.Exported = planted.OnlyRead
	planted.Shared.Limits[0] = 1
	hooks.OtherOwner = "mine"
	return &planted.Taken
}
