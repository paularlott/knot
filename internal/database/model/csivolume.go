package model

import (
	"github.com/paularlott/knot/internal/util"

	"go.yaml.in/yaml/v4"
)

//
// Define the data structures for CSI volumes
//

type CSIVolumeMountOptions struct {
	FsType     string   `yaml:"fs_type" json:"FsType" msgpack:"FsType"`
	MountFlags []string `yaml:"mount_flags" json:"MountFlags" msgpack:"MountFlags"`
}

type CSIVolumeCapability struct {
	AccessMode     string `yaml:"access_mode" json:"AccessMode" msgpack:"AccessMode"`
	AttachmentMode string `yaml:"attachment_mode" json:"AttachmentMode" msgpack:"AttachmentMode"`
}

type CSIVolume struct {
	Id           string                `yaml:"id" json:"ID" msgpack:"ID"`
	Name         string                `yaml:"name" json:"Name" msgpack:"Name"`
	Namespace    string                `yaml:"namespace" json:"Namespace" msgpack:"Namespace"`
	PuluginId    string                `yaml:"plugin_id" json:"PluginID" msgpack:"PluginID"`
	Type         string                `yaml:"type" json:"Type" msgpack:"Type"`
	MountOptions CSIVolumeMountOptions `yaml:"mount_options" json:"MountOptions" msgpack:"MountOptions"`
	CapacityMin  interface{}           `yaml:"capacity_min,omitempty" json:"RequestedCapacityMin,omitempty" msgpack:"RequestedCapacityMin,omitempty"`
	CapacityMax  interface{}           `yaml:"capacity_max,omitempty" json:"RequestedCapacityMax,omitempty" msgpack:"RequestedCapacityMax,omitempty"`
	Capabilities []CSIVolumeCapability `yaml:"capabilities,omitempty" json:"RequestedCapabilities,omitempty" msgpack:"RequestedCapabilities,omitempty"`
	Secrets      map[string]string     `yaml:"secrets,omitempty" json:"Secrets,omitempty" msgpack:"Secrets,omitempty"`
	Parameters   map[string]string     `yaml:"parameters,omitempty" json:"Parameters,omitempty" msgpack:"Parameters,omitempty"`
}

type CSIVolumes struct {
	Volumes []CSIVolume `yaml:"volumes" json:"Volumes" msgpack:"Volumes"`
}

func LoadVolumesFromYaml(yamlData string, t *Template, space *Space, user *User, variables map[string]interface{}) (*CSIVolumes, error) {
	var err error
	volumes := &CSIVolumes{}

	if space != nil || user != nil {
		yamlData, err = ResolveVariables(yamlData, t, space, user, variables)
		if err != nil {
			return nil, err
		}
	}

	err = yaml.Unmarshal([]byte(yamlData), volumes)
	if err != nil {
		return nil, err
	}

	// Fix up the capacity values & namespace
	for i, _ := range volumes.Volumes {
		if volumes.Volumes[i].CapacityMin != nil {
			switch volumes.Volumes[i].CapacityMin.(type) {
			case string:
				value, err := util.ConvertToBytes(volumes.Volumes[i].CapacityMin.(string))
				if err != nil {
					return nil, err
				}
				volumes.Volumes[i].CapacityMin = value
			}
		} else {
			volumes.Volumes[i].CapacityMin = nil
		}

		if volumes.Volumes[i].CapacityMax != nil {
			switch volumes.Volumes[i].CapacityMax.(type) {
			case string:
				value, err := util.ConvertToBytes(volumes.Volumes[i].CapacityMax.(string))
				if err != nil {
					return nil, err
				}
				volumes.Volumes[i].CapacityMax = value
			}
		} else {
			volumes.Volumes[i].CapacityMax = nil
		}

		// Fix namespace if nil then make default
		if volumes.Volumes[i].Namespace == "" {
			volumes.Volumes[i].Namespace = "default"
		}

		// default type to csi
		if volumes.Volumes[i].Type == "" {
			volumes.Volumes[i].Type = "csi"
		}

		// fix secrets and parameters
		if volumes.Volumes[i].Secrets == nil {
			volumes.Volumes[i].Secrets = make(map[string]string)
		}

		if volumes.Volumes[i].Parameters == nil {
			volumes.Volumes[i].Parameters = make(map[string]string)
		}
	}

	return volumes, nil
}
