# Whole GPU device passthrough

Passing through whole NVIDIA GPUs is the easiest scenario, as the GPU Operator can do almost all the work.
In this scenario, the complete PCI device is passed to the VM using VFIO.

## Passthrough - without DRA

1. Deploy the AI-RA-Core-GPU-Passthrough profile, which configures the NVIDIA GPU Operator with:
    * `sandboxWorkloads.enabled: true`
    * `sandboxWorkloads.defaultWorkload: "vm-passthrough"` 
    * `dcgm.enabled: false` and `dcgmExporter.enabled: false` (DCGM cannot be used on these hosts)
2. Optionally, label the nodes with `nvidia.com/gpu.workload.config: vm-passthrough`. If no label is set, the value from `sandboxWorkloads.defaultWorkload` gets used.
3. Wait for the GPU Operator pods to come up. Instead of the normal driver pods, sandbox pods will spin up that rebind the physical GPUs to the VFIO-PCI driver. The operator also registers the devices as extended resources with the kubelet device plugin.
4. Check the Node resource for new `nvidia.com/<gpu name>` extended resources
5. Register the GPU extended resources in the Kubevirt CR using the VMO GUI (Settings --> Kubevirt --> Host Devices --> Cluster Device Management)
6. Create a VM that includes a host device by navigating to the Hardware section --> Host Devices and selecting the extended resource for the GPU.

#### Notes

* For NvLink with multiple passed through GPUs on HGX hardware, you will need to run Fabric Manager inside the VM
* No support for Compute Domains (IMEX) capability (use DRA instead)
* No support for MIG (not compatible with VFIO)
* Should support mixed GPUs, each type gets registered as a unique extended resource.



## Passthrough - with DRA:

1. Deploy the AI-RA-Core-DRA-GPU-Passthrough profile, which configures the NVIDIA GPU Operator with:
    * DRA (disables `clusterPolicy`, enables `gpuCluster` and `nvidiaDriverCRD`)
    * `draDriver.featureGates.PassthroughSupport: true`
    * `draDriver.featureGates.DeviceMetadata: true`
    * `dcgm.enabled: false` and `dcgmExporter.enabled: false` (DCGM cannot be used on these hosts)
    * An example `ResourceClaimTemplate` for VFIO GPU passthrough by Kubevirt
2. Remove the `GPUsWithDRA` feature flag from the disabled list in the Kubevirt CR using the VMO GUI (Settings --> Kubevirt --> Developer Configuration --> Disabled feature gates)
3. Add the `GPUsWithDRA` feature flag in the Kubevirt CR using the VMO GUI (Settings --> Kubevirt --> Developer Configuration --> Feature gates)
4. Create a VM that includes GPU passthrough via a resource claim in the VM YAML (see [here](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-kubevirt-dra.html#create-a-vm-that-uses-the-gpu-claim))

#### Notes

* Fabric Manager and Compute Domains are handled by the GPU Operator in this scenario. Partitioning is possible, see [here](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-kubevirt-dra.html#optional-configure-fabric-manager-partitioning)
* No support for MIG (not compatible with VFIO)
* Should support mixed GPUs, use [CEL selectors](https://dra-driver-nvidia-gpu.sigs.k8s.io/docs/guides/gpu-allocation/allocating-gpus/#targeting-gpus) in the resourceClaimTemplate to request a specific GPU type.