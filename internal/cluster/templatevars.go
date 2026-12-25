package cluster

import (
	"math/rand"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/cluster/leafmsg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/sse"
)

// inOurZone reports whether a server is known to be in this one's zone.
func inOurZone(node *gossip.Node) bool {
	return node != nil && node.Metadata != nil && node.Metadata.Exists("zone") && node.Metadata.GetString("zone") == config.GetServerConfig().Zone
}

// templateVarsBetween returns the variables as they may pass between this
// server and another, either way. Local ones pass whole only within a zone:
// for a server elsewhere each is a withheld copy, deleted and with its id for
// its name, which removes the variable if it had it from before it was local.
func templateVarsBetween(node *gossip.Node, templateVars []*model.TemplateVar) []*model.TemplateVar {
	if inOurZone(node) {
		return templateVars
	}
	view := make([]*model.TemplateVar, len(templateVars))
	for i, templateVar := range templateVars {
		if templateVar.Local {
			withheld := *templateVar
			withheld.IsDeleted = true
			withheld.Value = ""
			withheld.Name = withheld.Id
			withheld.Zones = []string{}
			templateVar = &withheld
		}
		view[i] = templateVar
	}
	return view
}

// templateVarWithheld reports whether this is the copy of a local variable
// that other zones are sent. No variable can be named like an id, so one that
// was really deleted, which keeps its name, is not taken for it.
func templateVarWithheld(templateVar *model.TemplateVar) bool {
	return templateVar.Local && templateVar.IsDeleted && templateVar.Name == templateVar.Id
}

// sendTemplateVars sends variables to each of the servers itself. Local ones
// go only this way, as what is broadcast is passed on by servers of any zone.
func (c *Cluster) sendTemplateVars(nodes []*gossip.Node, templateVars []*model.TemplateVar) {
	for _, node := range nodes {
		view := templateVarsBetween(node, templateVars)
		if err := c.gossipCluster.SendTo(node, TemplateVarGossipMsg, &view); err != nil {
			c.logger.WithError(err).Error("Failed to send template vars")
		}
	}
}

func (c *Cluster) handleTemplateVarFullSync(sender *gossip.Node, packet *gossip.Packet) (interface{}, error) {
	c.logger.Debug("Received template vars full sync request")

	templateVars := []*model.TemplateVar{}
	if err := packet.Unmarshal(&templateVars); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal template vars full sync request")
		return nil, err
	}

	// Get the list of templates in the system
	db := database.GetInstance()
	existingTemplateVars, err := db.GetTemplateVars()
	if err != nil {
		return nil, err
	}

	// Merge the template vars in the background
	go c.mergeTemplateVars(templateVarsBetween(sender, templateVars))

	// Return the full dataset directly as response
	return templateVarsBetween(sender, existingTemplateVars), nil
}

func (c *Cluster) handleTemplateVarGossip(sender *gossip.Node, packet *gossip.Packet) error {
	c.logger.Trace("Received template var gossip request")

	templateVars := []*model.TemplateVar{}
	if err := packet.Unmarshal(&templateVars); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal template var gossip request")
		return err
	}
	templateVars = templateVarsBetween(sender, templateVars)

	// Merge the template vars in the background
	go func() {
		if err := c.mergeTemplateVars(templateVars); err != nil {
			c.logger.WithError(err).Error("Failed to merge template vars")
		}

		// Forward to any leaf nodes
		if len(c.leafSessions) > 0 {
			c.sendToLeafNodes(leafmsg.MessageGossipTemplateVar, &templateVars)
		}
	}()

	return nil
}

func (c *Cluster) GossipTemplateVar(templateVar *model.TemplateVar) {
	if c.gossipCluster != nil {
		c.logger.Trace("Gossipping template var")
		templateVars := []*model.TemplateVar{templateVar}
		if templateVar.Local {
			c.sendTemplateVars(c.gossipCluster.RoutableNodes(), templateVars)
		} else {
			c.gossipCluster.Send(TemplateVarGossipMsg, &templateVars)
		}
	}

	if len(c.leafSessions) > 0 {
		c.logger.Trace("Updating template var on leaf nodes")

		c.sendToLeafNodes(leafmsg.MessageGossipTemplateVar, &[]*model.TemplateVar{templateVar})
	}
}

func (c *Cluster) DoTemplateVarFullSync(node *gossip.Node) error {
	if c.gossipCluster != nil {
		// Get the list of templates in the system
		db := database.GetInstance()
		templateVars, err := db.GetTemplateVars()
		if err != nil {
			return err
		}

		// Exchange the template vars list with the remote node
		templateVars = templateVarsBetween(node, templateVars)
		if err := c.gossipCluster.SendToWithResponse(node, TemplateVarFullSyncMsg, &templateVars, &templateVars); err != nil {
			return err
		}

		// Merge the template vars with the local template vars
		if err := c.mergeTemplateVars(templateVarsBetween(node, templateVars)); err != nil {
			c.logger.WithError(err).Error("Failed to merge template vars")
			return err
		}
	}

	return nil
}

// templateVarSupersedes reports whether a received copy of a variable replaces
// the stored one. A withheld copy says nothing of a local variable this zone
// has, whichever server passed it on; and what this zone has of one replaces a
// withheld copy of the same change, as each server kept of the others' local
// variables when those were not shared.
func templateVarSupersedes(templateVar, stored *model.TemplateVar) bool {
	switch withheld := templateVarWithheld(templateVar); {
	case withheld && stored.Local && !stored.IsDeleted:
		return false
	case !withheld && templateVar.Local && templateVarWithheld(stored) && templateVar.UpdatedAt == stored.UpdatedAt:
		return true
	}
	return supersedes(templateVar.UpdatedAt, stored.UpdatedAt, templateVar.IsDeleted, stored.IsDeleted)
}

// Merges the template vars from a cluster member with the local template vars
func (c *Cluster) mergeTemplateVars(templateVars []*model.TemplateVar) error {
	c.logger.Trace("Merging template vars", "number_template_vars", len(templateVars))
	c.templateVarMergeMux.Lock()
	defer c.templateVarMergeMux.Unlock()

	// Get the list of templates in the system
	db := database.GetInstance()
	localTemplateVars, err := db.GetTemplateVars()
	if err != nil {
		return err
	}

	// Convert the list of local template vars to a map
	localTemplateVarsMap := make(map[string]*model.TemplateVar)
	for _, templateVar := range localTemplateVars {
		localTemplateVarsMap[templateVar.Id] = templateVar
	}

	// Merge the template vars
	for _, templateVar := range templateVars {
		if localTemplateVar, ok := localTemplateVarsMap[templateVar.Id]; ok {
			if templateVarSupersedes(templateVar, localTemplateVar) {
				if err := db.SaveTemplateVar(templateVar); err != nil {
					c.logger.Error("Failed to update template var", "error", err, "name", templateVar.Name)
				}

				if templateVar.IsDeleted {
					sse.PublishTemplateVarsDeleted(templateVar.Id)
				} else {
					sse.PublishTemplateVarsChanged(templateVar.Id)
				}
			}
		} else {
			// If the template var doesn't exist locally, create it (even if deleted) to prevent resurrection
			if err := db.SaveTemplateVar(templateVar); err != nil {
				c.logger.Error("Failed to save template var", "error", err, "name", templateVar.Name, "is_deleted", templateVar.IsDeleted)
			}

			if !templateVar.IsDeleted {
				sse.PublishTemplateVarsChanged(templateVar.Id)
			}
		}
	}

	return nil
}

// Gossips a subset of the template vars to the cluster
func (c *Cluster) gossipTemplateVars() {
	if c.gossipCluster == nil && len(c.leafSessions) == 0 {
		return
	}

	// Get the list of templates in the system
	db := database.GetInstance()
	templateVars, err := db.GetTemplateVars()
	if err != nil {
		c.logger.WithError(err).Error("Failed to get template variables")
		return
	}

	// Shuffle the template vars
	rand.Shuffle(len(templateVars), func(i, j int) {
		templateVars[i], templateVars[j] = templateVars[j], templateVars[i]
	})

	if c.gossipCluster != nil {
		batchSize := c.gossipCluster.CalcPayloadSize(len(templateVars))
		if batchSize > 0 {
			c.logger.Trace("Gossipping template vars", "batch_size", batchSize, "total", len(templateVars))

			// Get the 1st number of template vars up to the batch size & broadcast
			var clusterVars, localVars []*model.TemplateVar
			for _, templateVar := range templateVars[:batchSize] {
				if templateVar.Local {
					localVars = append(localVars, templateVar)
				} else {
					clusterVars = append(clusterVars, templateVar)
				}
			}
			if len(clusterVars) > 0 {
				c.gossipCluster.Send(TemplateVarGossipMsg, &clusterVars)
			}
			if len(localVars) > 0 {
				c.sendTemplateVars(c.gossipCluster.GetCandidates(), localVars)
			}
		}
	}

	if len(c.leafSessions) > 0 {
		batchSize := c.CalcLeafPayloadSize(len(templateVars))
		if batchSize > 0 {
			c.logger.Debug("Template vars to leaf nodes", "batch_size", batchSize, "total", len(templateVars))
			leafVars := templateVars[:batchSize]
			c.sendToLeafNodes(leafmsg.MessageGossipTemplateVar, &leafVars)
		}
	}
}
