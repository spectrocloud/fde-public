# Passing vGPU devices to VMs

Passing NVIDIA GRID vGPU devices to VMs is more complex, as you need to build the vgpu-manager image yourself and the current NVIDIA GPU Operator (26.7.x) lacks support for orchestrating vGPUs on modern GPUs.

## Modern GPUs no longer use mediates devices (MDEV)

Since the Ada Lovelace generation, NVIDIA GPUs have switched to the native SR-IOV VF technology for vGPUs. That means the following GPUs no longer use the mediated devices approach:
* Ada L-series (L2, L20, L4, L40, L40S)
* Hopper H-series (H20, H100, H200, H800)
* Blackwell B-series (B200, GB200 NVL4/NVL72, B300, GB300 NVL72)
* RTX PRO 6000 Blackwell Server Edition
* RTX PRO 4500 Blackwell Server Edition
* Rubin, Vera Rubin NVL72

For these GPUs, the NVIDIA GPU Operator can **only** create the VFs; it **cannot** orchestrate the assignment of vGPU types or setting up MIG-backed vGPUs. We will disable almost everything in the GPU Operator and use the AI Nodeprep Controller (v1.2.3 or later) to handle the missing steps.

## Building the vGPU Manager image (based on [this](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-kubevirt.html#building-the-nvidia-vgpu-manager-image) guide)

1. Download “NVIDIA AI Enterprise 9.1 Software Package for Linux KVM” from the NVAIE Licensing Portal, copy it to a Docker builder machine and unzip it.
2. On the Docker builder machine, clone the `gpu-driver-container` repo:
    ```
    git clone https://github.com/NVIDIA/gpu-driver-container
    cd gpu-driver-container
    cd vgpu-manager/ubuntu24.04
    ```
3. Copy the downloaded driver from `Host_Drivers` into the `vgpu-manager/ubuntu24.04` subdirectory, making sure to remove the `-aie` from the end of the filename:
    ```
    cp /path/to/zip/Host_Drivers/NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm-aie.run ./NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm.run
    ```
4. Set the variables for your registry that will host the container image:
    ```
    export PRIVATE_REGISTRY=my.registry.com/nvaie
    export VERSION=620.70.04
    export OS_TAG=ubuntu24.04
    ```
5. Build and push the image (make sure you’re logged into nvcr.io with Docker first)
    ```
    docker build \
      --build-arg DRIVER_VERSION=${VERSION} \
      -t ${PRIVATE_REGISTRY}/vgpu-manager:${VERSION}-${OS_TAG} . --push
    ```

## Deploy the cluster profile

1. Deploy the AI-RA-Core-vGPU profile, which enables only the vgpu-manager:
    * `sandboxWorkloads.enabled: true`
    * `sandboxWorkloads.defaultWorkload: "vm-vgpu"`
    * `vgpuDeviceManager.enabled: false`  (only supports MDEV)
    * `sandboxDevicePlugin.enabled: false`  (only supports MDEV)
    * `dcgm.enabled: false` and `dcgmExporter.enabled: false`
    * `vgpuManager.enabled: true`
    * `vgpuManager.repository: my.registry.com/nvaie`
    * `vgpuManager.image: vgpu-manager`
    * `vgpuManager.version: "620.70.04"`
    * `vgpuManager.imagePullSecrets: ["vgpu-pull-secret"]`
    * Adds a `Secret` manifest named `vgpu-pull-secret` to the GPU Operator pack with the `dockerconfigjson` for your registry credentials
2. Set the desired vGPU type in the AI Nodeprep `NodeprepProfile` manifest:
    ```
    spec:
      devicePassthrough:
        enabled: true
        deviceIDs:
        - 10de:2bb5            # Provide device IDs of GPUs to manage here
        iommuPassthrough: true
        setvGPUs: true
        vGPUType: DC-2-48C     # Supports regular and MIG-backed profiles
    ```
3. Ensure Kubevirt is 1.9.0 or newer
4. Register the GPU extended resources in the Kubevirt CR using the VMO GUI
    * Set the resource name to `nvidia.com/NVIDIA_<vGPU type>`
    * Set `externalResourceProvider` to `false`
    * Kubevirt will detect the vGPUs and register them as extended resources on the node
5. Create a VM that includes a vGPU host device by navigating to the Hardware section --> Host Devices and selecting the extended resource for the vGPU.
6. On the VM, install the vGPU GRID driver, not the regular NVIDIA driver. It is part of the downloaded NVAIE package, under `Guest_Drivers/nvidia-linux-grid-620_620.70.10_amd64.deb` 

#### Notes
* Live migration is not yet supported for VF-based vGPUs, it is being worked on for a future version of Kubevirt (1.11.x or later)