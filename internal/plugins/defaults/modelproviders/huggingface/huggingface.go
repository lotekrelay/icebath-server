package huggingface

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	huggingfaceconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/huggingface/models"
)

func Register(registries *plugins.Registries) {
	huggingfaceconfig.Register(registries.Config)
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
	registerTokenizers(registries.Tokenizers)
	// Offer datasets in the token's account as an upload destination for sessions and trajectories.
	models.RegisterUploads(registries.Sessions)
}
