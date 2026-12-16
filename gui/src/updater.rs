//! Updates for the released app, through the Sparkle framework the release build puts in
//! `Contents/Frameworks`. Sparkle reads the feed address and the public key that updates must
//! be signed with from the app's Info.plist, checks once a day, and asks before it installs.
//! A build without the framework, such as the one `gui/run` makes, has no updater.
//!
//! The framework is loaded at launch and called through the Objective-C runtime, so the app
//! links nothing and a development build needs no copy of it.
use std::ffi::{CString, c_char, c_void};

#[link(name = "objc")]
unsafe extern "C" {
    fn objc_getClass(name: *const c_char) -> *mut c_void;
    fn sel_registerName(name: *const c_char) -> *mut c_void;
    fn objc_msgSend();
}

/// Sparkle's standard updater: its scheduled checks, its own windows, and one menu action.
pub struct Updater {
    controller: *mut c_void,
}

impl gpui::Global for Updater {}

fn sel(name: &str) -> *mut c_void {
    let name = CString::new(name).unwrap_or_default();
    // SAFETY: a NUL-terminated name; the runtime copies it.
    unsafe { sel_registerName(name.as_ptr()) }
}

impl Updater {
    /// Loads the framework this app carries and returns its updater class, or nothing when
    /// the app carries none or it does not load.
    fn class() -> Option<*mut c_void> {
        let framework = crate::live::bundle_dir()?.parent()?.join("Frameworks/Sparkle.framework/Sparkle");
        if !framework.is_file() {
            return None;
        }
        let path = CString::new(framework.to_str()?).ok()?;
        // SAFETY: dlopen of a library inside this app's own signed bundle, by absolute path.
        if unsafe { libc::dlopen(path.as_ptr(), libc::RTLD_NOW | libc::RTLD_GLOBAL) }.is_null() {
            eprintln!("coop-gui: the updater did not load from {}", framework.display());
            return None;
        }
        // SAFETY: a lookup by a constant NUL-terminated name.
        let class = unsafe { objc_getClass(c"SPUStandardUpdaterController".as_ptr()) };
        (!class.is_null()).then_some(class)
    }

    /// Whether this app carries an updater that loads.
    pub fn available() -> bool {
        Self::class().is_some()
    }

    /// Starts the updater when this app carries Sparkle. Call it on the main thread, once.
    pub fn start() -> Option<Self> {
        let class = Self::class()?;
        // SAFETY: the class and selectors are Sparkle 2's documented programmatic setup. Each
        // call casts objc_msgSend to the exact C signature of the method it sends.
        unsafe {
            let send: extern "C" fn(*mut c_void, *mut c_void) -> *mut c_void = std::mem::transmute(objc_msgSend as unsafe extern "C" fn());
            let allocated = send(class, sel("alloc"));
            let init: extern "C" fn(*mut c_void, *mut c_void, bool, *mut c_void, *mut c_void) -> *mut c_void =
                std::mem::transmute(objc_msgSend as unsafe extern "C" fn());
            let nil = std::ptr::null_mut();
            let controller = init(allocated, sel("initWithStartingUpdater:updaterDelegate:userDriverDelegate:"), true, nil, nil);
            (!controller.is_null()).then_some(Self { controller })
        }
    }

    /// Checks now and shows Sparkle's window with the answer.
    pub fn check(&self) {
        // SAFETY: -checkForUpdates: takes the sender, which may be nil; called on the main thread.
        unsafe {
            let send: extern "C" fn(*mut c_void, *mut c_void, *mut c_void) = std::mem::transmute(objc_msgSend as unsafe extern "C" fn());
            send(self.controller, sel("checkForUpdates:"), std::ptr::null_mut());
        }
    }
}

/// The app and its companion CLI are versioned separately. Cargo's version is a placeholder.
pub fn app_version() -> &'static str {
    use objc2_foundation::{NSBundle, NSString};
    static LABEL: std::sync::OnceLock<String> = std::sync::OnceLock::new();
    LABEL.get_or_init(|| {
        let bundle = NSBundle::mainBundle();
        let read = |key: &str| {
            let value = bundle.objectForInfoDictionaryKey(&NSString::from_str(key))?;
            Some(value.downcast_ref::<NSString>()?.to_string())
        };
        version_label(read("CFBundleShortVersionString").as_deref(), read("CFBundleVersion").as_deref())
    })
}

fn version_label(version: Option<&str>, build: Option<&str>) -> String {
    let version = version.filter(|s| !s.is_empty()).unwrap_or("Development build");
    match build.filter(|s| !s.is_empty()) {
        Some(build) => format!("{version} ({build})"),
        None => version.to_string(),
    }
}

#[test]
fn version_reports_the_bundle_and_never_the_placeholder_crate_version() {
    assert_eq!(version_label(Some("18.1.0"), Some("4280")), "18.1.0 (4280)");
    assert_eq!(version_label(Some("18.1.0"), None), "18.1.0");
    assert_eq!(version_label(None, None), "Development build");
    assert_eq!(version_label(Some(""), Some("4")), "Development build (4)");
}
