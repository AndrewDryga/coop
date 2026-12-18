//! Optional, signed Sparkle 2 framework. The scheduler, preferences, feed, signature
//! verification and interactive installer all belong to Sparkle, including on manual checks.
use block2::{DynBlock, RcBlock};
use objc2::{
    DefinedClass, MainThreadMarker, MainThreadOnly, define_class, msg_send,
    rc::{Allocated, Retained},
    runtime::{AnyClass, AnyObject, NSObject, NSObjectProtocol},
};
use std::cell::{Cell, RefCell};
use std::ffi::CString;

#[derive(Default)]
struct Reminders {
    offer: Cell<bool>,
    install: RefCell<Option<RcBlock<dyn Fn()>>>,
}

define_class!(
    // SAFETY: plain NSObject, used only on the app thread. Selectors and signatures
    // follow SPUStandardUserDriverDelegate and SPUUpdaterDelegate in Sparkle 2.
    #[unsafe(super = NSObject)]
    #[name = "CoopUpdateDelegate"]
    #[thread_kind = MainThreadOnly]
    #[ivars = Reminders]
    struct Delegate;

    unsafe impl NSObjectProtocol for Delegate {}

    impl Delegate {
        #[unsafe(method(supportsGentleScheduledUpdateReminders))]
        fn gentle(&self) -> bool { true }

        #[unsafe(method(standardUserDriverShouldHandleShowingScheduledUpdate:andInImmediateFocus:))]
        fn should_show(&self, item: &AnyObject, _focused: bool) -> bool {
            // Leave urgent alerts to Sparkle. Ordinary updates wait in the sidebar.
            unsafe { msg_send![item, isCriticalUpdate] }
        }

        #[unsafe(method(standardUserDriverWillHandleShowingUpdate:forUpdate:state:))]
        fn show(&self, _handled: bool, _item: &AnyObject, _state: &AnyObject) {
            self.ivars().offer.set(true);
        }

        #[unsafe(method(standardUserDriverWillFinishUpdateSession))]
        fn finish(&self) { self.ivars().offer.set(false); }

        #[unsafe(method(updater:willInstallUpdateOnQuit:immediateInstallationBlock:))]
        fn ready(&self, _updater: &AnyObject, item: &AnyObject, install: &DynBlock<dyn Fn()>) -> bool {
            if unsafe { msg_send![item, isCriticalUpdate] } {
                false
            } else {
                // YES holds this update cycle open. Keep an explicit install action
                // even if idle installation is disabled. Normal quit still installs.
                *self.ivars().install.borrow_mut() = Some(install.copy());
                true
            }
        }

        #[unsafe(method(updater:didAbortWithError:))]
        fn abort(&self, _updater: &AnyObject, _error: &AnyObject) {
            self.ivars().offer.set(false);
            self.ivars().install.take();
        }
    }
);

pub struct Updater {
    controller: Retained<AnyObject>,
    // The controller keeps only weak references to both delegates.
    delegate: Retained<Delegate>,
}
impl gpui::Global for Updater {}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Status {
    pub checks: bool,
    pub downloads: bool,
    pub offered: bool,
    pub ready: bool,
    /// Kept as the time and formatted when drawn, so "Last checked 5m ago" ages.
    pub last_check: Option<std::time::SystemTime>,
}

impl Status {
    pub fn checked(self) -> String {
        self.checked_at(std::time::SystemTime::now())
    }

    fn checked_at(self, now: std::time::SystemTime) -> String {
        match self.last_check {
            Some(at) => format!("Last checked {}", crate::model::fmt_ago_from(at, now)),
            None => NO_CHECKS.into(),
        }
    }
}

pub const NO_CHECKS: &str = "No update checks yet";

impl Updater {
    fn class() -> Option<&'static AnyClass> {
        let framework = crate::live::bundle_dir()?.parent()?.join("Frameworks/Sparkle.framework/Sparkle");
        if !framework.is_file() {
            return None;
        }
        let path = CString::new(framework.to_str()?).ok()?;
        // SAFETY: absolute path in our own signed bundle. Keep it loaded for the process lifetime.
        if unsafe { libc::dlopen(path.as_ptr(), libc::RTLD_NOW | libc::RTLD_GLOBAL) }.is_null() {
            eprintln!("coop-gui: the updater did not load from {}", framework.display());
            return None;
        }
        AnyClass::get(c"SPUStandardUpdaterController")
    }

    pub fn available() -> bool {
        Self::class().is_some()
    }

    pub fn start() -> Option<Self> {
        let class = Self::class()?;
        let delegate = Delegate::alloc(MainThreadMarker::new()?).set_ivars(Reminders::default());
        // SAFETY: NSObject init and the SPUStandardUpdaterController designated initializer.
        unsafe {
            let delegate: Retained<Delegate> = msg_send![super(delegate), init];
            let allocated: Allocated<AnyObject> = msg_send![class, alloc];
            let controller: Option<Retained<AnyObject>> = msg_send![allocated,
                initWithStartingUpdater: true, updaterDelegate: &*delegate, userDriverDelegate: &*delegate];
            let this = Self { controller: controller?, delegate };
            // Sparkle allows a launch check before the next run loop turn. After
            // that its own scheduler uses the interval in the app's Info.plist.
            let updater = this.updater();
            let enabled: bool = msg_send![&*updater, automaticallyChecksForUpdates];
            if enabled {
                let _: () = msg_send![&*updater, checkForUpdatesInBackground];
            }
            Some(this)
        }
    }

    fn updater(&self) -> Retained<AnyObject> {
        // SAFETY: SPUStandardUpdaterController owns a non-null SPUUpdater.
        unsafe { msg_send![&*self.controller, updater] }
    }

    pub fn status(&self) -> Status {
        let updater = self.updater();
        // SAFETY: SPUUpdater main-thread properties. lastUpdateCheckDate is nullable NSDate.
        unsafe {
            let date: Option<Retained<AnyObject>> = msg_send![&*updater, lastUpdateCheckDate];
            Status {
                checks: msg_send![&*updater, automaticallyChecksForUpdates],
                downloads: msg_send![&*updater, automaticallyDownloadsUpdates],
                offered: self.delegate.ivars().offer.get(),
                ready: self.delegate.ivars().install.borrow().is_some(),
                last_check: date.and_then(|d| {
                    let seconds: f64 = msg_send![&*d, timeIntervalSince1970];
                    std::time::UNIX_EPOCH.checked_add(std::time::Duration::try_from_secs_f64(seconds).ok()?)
                }),
            }
        }
    }

    pub fn set_checks(&self, enabled: bool) {
        // SAFETY: SPUUpdater persists these BOOL preferences in the app's defaults.
        unsafe {
            let _: () = msg_send![&*self.updater(), setAutomaticallyChecksForUpdates: enabled];
        }
    }

    pub fn set_downloads(&self, enabled: bool) {
        unsafe {
            let _: () = msg_send![&*self.updater(), setAutomaticallyDownloadsUpdates: enabled];
        }
    }

    pub fn check(&self) {
        // SAFETY: -checkForUpdates: accepts a nil sender and also brings an existing offer forward.
        unsafe {
            let _: () = msg_send![&*self.controller, checkForUpdates: Option::<&AnyObject>::None];
        }
    }

    pub fn install(&self) {
        let install = self.delegate.ivars().install.take();
        if let Some(install) = install {
            install.call(());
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::{Duration, UNIX_EPOCH};

    #[test]
    fn last_checked_keeps_the_time_so_its_words_age() {
        let at = UNIX_EPOCH + Duration::from_secs(1_800_000_000);
        let status = Status { checks: true, downloads: false, offered: false, ready: false, last_check: Some(at) };
        assert_eq!(status.checked_at(at + Duration::from_secs(120)), "Last checked 2m ago");
        assert_eq!(status.checked_at(at + Duration::from_secs(2 * 86_400)), "Last checked 2d ago");
        assert_eq!(Status { last_check: None, ..status }.checked_at(at), NO_CHECKS);
    }
}
