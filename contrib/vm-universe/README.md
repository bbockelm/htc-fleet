# A fleet machine in a VM universe job

These files make an HTCondor VM universe job whose VM joins a fleet as a
machine. Such a machine is good for testing: it starts from a clean
distribution image every time, installs htc-zygote with the fleet's
`install.sh`, and keeps the same identity in the fleet from one job to the
next.

The VM runs the htc-zygote that the service offers when it boots, so it is
never behind.

## What it needs

- An HTCondor pool with KVM VM universe machines (`HasVM`).
- A distribution's cloud image that runs cloud-init: AlmaLinux, Rocky or
  another EL 9 or later; or Ubuntu 22.04 or later.
- Go, to make the host key; and `xorriso`, `genisoimage`, `mkisofs` or (on a
  Mac) `hdiutil`, to make the seed.

## Make it

1. Get the cloud image and give it room for the EP's images and jobs:

   ```sh
   curl -fLO https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/AlmaLinux-9-GenericCloud-latest.x86_64.qcow2
   qemu-img convert -O qcow2 AlmaLinux-9-GenericCloud-latest.x86_64.qcow2 fleet-vm.qcow2
   qemu-img resize fleet-vm.qcow2 60G
   ```

   Check the image against the distribution's checksums.

2. Make the host key, from the top of this repository. It prints the key's
   thumbprint:

   ```sh
   go run ./contrib/vm-universe/hostkey host.key
   ```

   The key is the machine's identity in the fleet: anyone with it can act as
   the machine. Keep it as you would a password.

3. Make the seed disk:

   ```sh
   contrib/vm-universe/make-seed.sh -s https://fleet.example.org -k host.key -n fleet-vm-1 -o seed.img
   ```

   The seed holds the key, so keep it as private as the key.

4. Let the key join. A VM has no console for a device code, so add the
   thumbprint to a list of known machines in htc-fleetd (staff, Machine
   lists), with the profile the machine should run:

   ```
   thumbprint,label
   <thumbprint>,fleet-vm-1
   ```

   After it has joined once, the key lets it back in on every boot.

5. Copy `fleet-vm.qcow2`, `seed.img` and `example.sub` to the access point,
   in a directory only you can read, and submit `example.sub`. Change its
   requirements and size to suit the pool and the profile.

## Try it without a pool

QEMU boots the same disks. Without KVM, EL 9 needs `-cpu max`, since it needs
x86-64-v2:

```sh
qemu-img create -f qcow2 -F qcow2 -b fleet-vm.qcow2 run.qcow2
qemu-system-x86_64 -cpu max -m 4096 -smp 4 -nographic \
  -drive file=run.qcow2,if=virtio,format=qcow2 \
  -drive file=seed.img,if=virtio,format=raw,readonly=on \
  -netdev user,id=n0 -device virtio-net-pci,netdev=n0
```

The boot script writes to the console and to `/var/log/fleet-vm-boot.log`.
Once it has joined, the machine's logs are on its page in htc-fleetd.

## How it works

- The seed is a second virtio disk, not a CD-ROM: on EL 9, libvirt gives a VM a
  q35 machine, which has no IDE bus for one. cloud-init's NoCloud source
  finds the disk by its label, `cidata`.
- cloud-init copies the boot script and the key from the seed, unmounts the
  seed, and runs the script. The script installs Docker from Docker's
  repository, puts the key at `/var/lib/htc-zygote/host.key`, installs
  htc-zygote from the service and enrolls.
- `vm_no_output_vm = true` throws the disk away at the end of the job, so the
  next job starts clean.
