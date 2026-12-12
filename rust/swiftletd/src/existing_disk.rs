//! The root disk of a guest that boots from its operator's PVC
//! (`spec.rootPVCRef`, #1047).
//!
//! The controller can only see the PVC object, so what is in it is checked
//! here, before the hypervisor starts: a qcow2 file or an empty volume would
//! otherwise give a guest that is "Running" and never boots.
//!
//! A Filesystem volume is written by its users, and this container is
//! privileged: a symlink or device node named `image.raw` could lead to the
//! node's own disks. Only a regular file is accepted, and the hypervisor gets
//! the file that was checked, through this process's descriptor, not its name.

use std::fs::{File, OpenOptions};
use std::io::{ErrorKind, Read};
use std::os::fd::IntoRawFd;
use std::os::unix::fs::{FileTypeExt, OpenOptionsExt};
use std::path::{Path, PathBuf};

/// Where a Filesystem volume is mounted. Must match
/// `runtimeintent.ExistingRootPath`.
pub const VOLUME_DIR: &str = "/var/lib/kubeswift/disks/root-pvc";

/// The kubelet reads a container's termination message from here.
const TERMINATION_LOG: &str = "/dev/termination-log";

/// The disk file names accepted in a Filesystem volume, in order.
const NAMES: [&str; 2] = ["image.raw", "disk.img"];

/// Checks the disk behind `disk_path` and, for a Filesystem volume, makes
/// `disk_path` lead to the disk file in `volume_dir`. The error is for the
/// operator.
pub fn prepare(disk_path: &Path, volume_dir: &Path) -> Result<(), String> {
    if let Ok(m) = std::fs::metadata(disk_path) {
        if m.file_type().is_block_device() {
            let mut dev = File::open(disk_path)
                .map_err(|e| format!("cannot read the root disk device: {}", e))?;
            return check_header(&mut dev, "the volume");
        }
    }
    let (name, mut file) = open_disk_file(volume_dir)?;
    check_header(&mut file, name)?;

    // Held open until this process exits, so the name below stays valid.
    let fd = file.into_raw_fd();
    let target = PathBuf::from(format!("/proc/{}/fd/{}", std::process::id(), fd));
    let link = || -> std::io::Result<()> {
        if let Some(dir) = disk_path.parent() {
            std::fs::create_dir_all(dir)?;
        }
        match std::fs::remove_file(disk_path) {
            Err(e) if e.kind() != ErrorKind::NotFound => return Err(e),
            _ => {}
        }
        std::os::unix::fs::symlink(&target, disk_path)
    };
    link().map_err(|e| format!("cannot link {}: {}", disk_path.display(), e))
}

fn open_disk_file(dir: &Path) -> Result<(&'static str, File), String> {
    for name in NAMES {
        let opened = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
            .open(dir.join(name));
        let file = match opened {
            Ok(f) => f,
            Err(e) if e.kind() == ErrorKind::NotFound => continue,
            Err(e) if e.raw_os_error() == Some(libc::ELOOP) => {
                return Err(format!(
                    "{} in the volume is a symbolic link, not a file",
                    name
                ))
            }
            Err(e) => return Err(format!("cannot open {} in the volume: {}", name, e)),
        };
        match file.metadata() {
            Ok(m) if m.is_file() => return Ok((name, file)),
            Ok(_) => return Err(format!("{} in the volume is not a regular file", name)),
            Err(e) => return Err(format!("cannot read {} in the volume: {}", name, e)),
        }
    }
    Err("the volume has no image.raw (or disk.img) in its root; a volumeMode Filesystem PVC holds the disk as a raw image file with that name".to_string())
}

/// Refuses a disk that cannot boot: another image format, or no partition
/// table. `what` names the disk in the message.
fn check_header(disk: &mut impl Read, what: &str) -> Result<(), String> {
    let mut head = Vec::with_capacity(8192);
    disk.take(8192)
        .read_to_end(&mut head)
        .map_err(|e| format!("cannot read {}: {}", what, e))?;
    let at = |offset: usize, magic: &[u8]| head.get(offset..offset + magic.len()) == Some(magic);
    let format = if at(0, b"QFI\xfb") {
        "qcow2"
    } else if at(0, b"KDMV") {
        "VMDK"
    } else if at(0, b"vhdxfile") {
        "VHDX"
    } else {
        ""
    };
    if !format.is_empty() {
        return Err(format!(
            "{} holds a {} image; the disk must be raw (convert it with qemu-img convert -O raw)",
            what, format
        ));
    }
    // MBR (a GPT disk has a protective one), or a GPT header on 512-byte or
    // 4096-byte sectors.
    if at(510, &[0x55, 0xaa]) || at(512, b"EFI PART") || at(4096, b"EFI PART") {
        return Ok(());
    }
    Err(format!(
        "{} has no partition table, so it is not a bootable disk image",
        what
    ))
}

/// Leaves the cause where the controller reads it (the guest's StorageReady
/// condition) and ends the launcher.
pub fn refuse(why: &str) -> ! {
    log::error!("root_disk_unsupported: {}", why);
    if let Err(e) = std::fs::write(TERMINATION_LOG, format!("RootDiskUnsupported: {}", why)) {
        log::error!("termination_message_failed: {}", e);
    }
    std::process::exit(1);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn mbr() -> Vec<u8> {
        let mut d = vec![0u8; 1 << 20];
        d[510] = 0x55;
        d[511] = 0xaa;
        d
    }

    fn dirs() -> (tempfile::TempDir, PathBuf, PathBuf) {
        let t = tempfile::tempdir().unwrap();
        let vol = t.path().join("root-pvc");
        std::fs::create_dir(&vol).unwrap();
        let disk = t.path().join("root/image.raw");
        (t, vol, disk)
    }

    #[test]
    fn links_image_raw_and_prefers_it() {
        let (_t, vol, disk) = dirs();
        std::fs::write(vol.join("disk.img"), b"other").unwrap();
        std::fs::write(vol.join("image.raw"), mbr()).unwrap();
        prepare(&disk, &vol).unwrap();
        assert_eq!(std::fs::read(&disk).unwrap().len(), 1 << 20);
        // Writing through the link writes the volume's file.
        std::fs::write(&disk, b"x").unwrap();
        assert_eq!(std::fs::read(vol.join("image.raw")).unwrap(), b"x");
    }

    #[test]
    fn falls_back_to_disk_img_and_replaces_a_stale_link() {
        let (_t, vol, disk) = dirs();
        std::fs::write(vol.join("disk.img"), mbr()).unwrap();
        std::fs::create_dir_all(disk.parent().unwrap()).unwrap();
        std::os::unix::fs::symlink("/nonexistent", &disk).unwrap();
        prepare(&disk, &vol).unwrap();
        assert_eq!(std::fs::read(&disk).unwrap().len(), 1 << 20);
    }

    #[test]
    fn the_checked_file_is_used_even_if_its_name_is_replaced() {
        let (_t, vol, disk) = dirs();
        std::fs::write(vol.join("image.raw"), mbr()).unwrap();
        prepare(&disk, &vol).unwrap();
        std::fs::remove_file(vol.join("image.raw")).unwrap();
        std::os::unix::fs::symlink("/etc/hostname", vol.join("image.raw")).unwrap();
        assert_eq!(std::fs::read(&disk).unwrap().len(), 1 << 20);
    }

    #[test]
    fn refuses_what_cannot_be_the_disk() {
        let (t, vol, disk) = dirs();
        assert!(prepare(&disk, &vol).unwrap_err().contains("no image.raw"));

        let secret = t.path().join("secret");
        std::fs::write(&secret, mbr()).unwrap();
        std::os::unix::fs::symlink(&secret, vol.join("image.raw")).unwrap();
        assert!(prepare(&disk, &vol).unwrap_err().contains("symbolic link"));
        std::fs::remove_file(vol.join("image.raw")).unwrap();

        std::fs::create_dir(vol.join("image.raw")).unwrap();
        assert!(prepare(&disk, &vol).unwrap_err().contains("not a regular"));
        assert!(!disk.exists());
    }

    #[test]
    fn header_rules() {
        let check = |d: &[u8]| check_header(&mut &d[..], "image.raw");
        assert!(check(&mbr()).is_ok());
        let mut gpt4k = vec![0u8; 8192];
        gpt4k[4096..4104].copy_from_slice(b"EFI PART");
        assert!(check(&gpt4k).is_ok());
        let mut qcow = mbr();
        qcow[..4].copy_from_slice(b"QFI\xfb");
        assert!(check(&qcow).unwrap_err().contains("qcow2"));
        assert!(check(b"vhdxfile").unwrap_err().contains("VHDX"));
        assert!(check(&[0u8; 8192])
            .unwrap_err()
            .contains("no partition table"));
        assert!(check(b"").unwrap_err().contains("no partition table"));
    }
}
