// Copyright IBM Corp. 2013, 2026
// SPDX-License-Identifier: MPL-2.0

package ecs

import (
	"context"
	"fmt"
	"time"

	"github.com/aliyun/alibaba-cloud-sdk-go/sdk/requests"
	"github.com/aliyun/alibaba-cloud-sdk-go/services/ecs"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
	confighelper "github.com/hashicorp/packer-plugin-sdk/template/config"
)

type stepRegionCopyAlicloudImage struct {
	AlicloudImageDestinationRegions []string
	AlicloudImageDestinationNames   []string
	RegionId                        string
	WaitCopyingImageReadyTimeout    int
}

func (s *stepRegionCopyAlicloudImage) Run(ctx context.Context, state multistep.StateBag) multistep.StepAction {
	config := state.Get("config").(*Config)

	// When the image is configured to be encrypted, we must include the source
	// region itself in the destination list. CopyImage within the same region is
	// the API operation that produces an encrypted copy of the original image,
	// so skipping the source region would leave no encrypted image behind. The
	// name of that encrypted copy is resolved from config.AlicloudImageName in
	// buildCopyImageRequest, so it must NOT be appended to the destination names
	// here: appending it would shift the names and misalign them with the
	// regions whenever image_copy_names is shorter than image_copy_regions.
	if config.ImageEncrypted != confighelper.TriUnset {
		s.AlicloudImageDestinationRegions = append(s.AlicloudImageDestinationRegions, s.RegionId)
	}

	if len(s.AlicloudImageDestinationRegions) == 0 {
		return multistep.ActionContinue
	}

	client := state.Get("client").(*ClientWrapper)
	ui := state.Get("ui").(packersdk.Ui)

	srcImageId := state.Get("alicloudimage").(string)
	alicloudImages := state.Get("alicloudimages").(map[string]string)

	// CopyImage requires the source image to be Available (100% progress).
	// With complete_on_image_instant_access the previous step may have returned
	// while the image is only Usable, so wait for the source image to become
	// Available before copying it.
	if config.CompleteOnImageInstantAccess {
		ui.Message(fmt.Sprintf("Waiting for source image %s in %s to become available before copying...", srcImageId, s.RegionId))
		if _, err := client.WaitForImageStatus(s.RegionId, srcImageId, ImageStatusAvailable, time.Duration(s.WaitCopyingImageReadyTimeout)*time.Second); err != nil {
			return halt(state, err, fmt.Sprintf("Timeout waiting source image %s to become available before copying", srcImageId))
		}
	}

	ui.Say(fmt.Sprintf("Coping image %s from %s...", srcImageId, s.RegionId))
	crossRegionIndex := -1
	for _, destinationRegion := range s.AlicloudImageDestinationRegions {
		// Normally there is no reason to copy an image to the same region it
		// already lives in. However, when image encryption is enabled, CopyImage
		// must still be invoked for the source region so that an encrypted copy
		// of the image is created. Do not simplify this to a plain same-region
		// skip without considering the encryption use case.
		if destinationRegion == s.RegionId && !config.ImageEncrypted.True() {
			continue
		}

		if destinationRegion != s.RegionId {
			crossRegionIndex++
		}
		copyImageRequest := s.buildCopyImageRequest(destinationRegion, config, srcImageId, crossRegionIndex)

		imageResponse, err := client.CopyImage(copyImageRequest)
		if err != nil {
			return halt(state, err, "Error copying images")
		}

		alicloudImages[destinationRegion] = imageResponse.ImageId
		ui.Message(fmt.Sprintf("Copy image from %s(%s) to %s(%s)", s.RegionId, srcImageId, destinationRegion, imageResponse.ImageId))
	}

	if config.ImageEncrypted != confighelper.TriUnset {
		if _, err := client.WaitForImageStatus(s.RegionId, alicloudImages[s.RegionId], ImageStatusAvailable, time.Duration(s.WaitCopyingImageReadyTimeout)*time.Second); err != nil {
			return halt(state, err, fmt.Sprintf("Timeout waiting image %s finish copying", alicloudImages[s.RegionId]))
		}
	}

	for copiedRegionId, copiedImageId := range alicloudImages {
		if copiedImageId == srcImageId || copiedRegionId == s.RegionId {
			continue
		}
		ui.Message(fmt.Sprintf("Waiting for copied image %s in %s to become available...", copiedImageId, copiedRegionId))
		if _, err := client.WaitForImageStatus(copiedRegionId, copiedImageId, ImageStatusAvailable, time.Duration(s.WaitCopyingImageReadyTimeout)*time.Second); err != nil {
			return halt(state, err, fmt.Sprintf("Timeout waiting copied image %s in %s to become available", copiedImageId, copiedRegionId))
		}
	}

	return multistep.ActionContinue
}

func (s *stepRegionCopyAlicloudImage) buildCopyImageRequest(destinationRegion string, config *Config, srcImageId string, crossRegionIndex int) *ecs.CopyImageRequest {
	// Leave the destination image name empty by default so that ECS auto-generates
	// a unique name. Cross-region copies are named by their position among the
	// cross-region destinations, so a partial image_copy_names list leaves the
	// remaining regions unnamed instead of shifting the names onto the wrong
	// regions. Reusing config.AlicloudImageName for every destination region
	// would force them to share the same name, causing conflicts on re-runs
	// unless image_force_delete is enabled.
	ecsImageName := ""
	if destinationRegion == s.RegionId {
		// A same-region copy only happens when encryption is enabled, and it is
		// the encrypted replacement of the temporary source image, so it takes
		// over the configured image name.
		if config.ImageEncrypted.True() {
			ecsImageName = config.AlicloudImageName
		}
	} else if crossRegionIndex >= 0 && crossRegionIndex < len(s.AlicloudImageDestinationNames) {
		ecsImageName = s.AlicloudImageDestinationNames[crossRegionIndex]
	}

	copyImageRequest := ecs.CreateCopyImageRequest()
	copyImageRequest.RegionId = s.RegionId
	copyImageRequest.ImageId = srcImageId
	copyImageRequest.DestinationRegionId = destinationRegion
	copyImageRequest.DestinationImageName = ecsImageName
	copyImageRequest.ResourceGroupId = config.AlicloudResourceGroupId
	if config.ImageEncrypted.True() {
		copyImageRequest.Encrypted = requests.NewBoolean(true)
		if destinationRegion == s.RegionId {
			if config.KMSKeyId != "" {
				copyImageRequest.KMSKeyId = config.KMSKeyId
			}
		} else {
			if crossRegionIndex < len(config.ImageCopyKMSKeyIds) && config.ImageCopyKMSKeyIds[crossRegionIndex] != "" {
				copyImageRequest.KMSKeyId = config.ImageCopyKMSKeyIds[crossRegionIndex]
			}
		}
	}

	return copyImageRequest
}

func (s *stepRegionCopyAlicloudImage) Cleanup(state multistep.StateBag) {
	_, cancelled := state.GetOk(multistep.StateCancelled)
	_, halted := state.GetOk(multistep.StateHalted)

	if !cancelled && !halted {
		return
	}

	ui := state.Get("ui").(packersdk.Ui)
	ui.Say("Stopping copy image because cancellation or error...")

	client := state.Get("client").(*ClientWrapper)
	alicloudImages := state.Get("alicloudimages").(map[string]string)
	srcImageId := state.Get("alicloudimage").(string)

	for copiedRegionId, copiedImageId := range alicloudImages {
		if copiedImageId == srcImageId {
			continue
		}

		cancelCopyImageRequest := ecs.CreateCancelCopyImageRequest()
		cancelCopyImageRequest.RegionId = copiedRegionId
		cancelCopyImageRequest.ImageId = copiedImageId
		if _, err := client.CancelCopyImage(cancelCopyImageRequest); err != nil {

			ui.Error(fmt.Sprintf("Error cancelling copy image: %v", err))
		}
	}
}
