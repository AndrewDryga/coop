// Package zombiegroup gives Linux tests a process group whose last member is a killed zombie nothing
// reaps, as a worker container that runs Coop as PID 1 without an init leaves one: PID 1 inherits
// every orphan and, like Go, reaps only the processes it started. It is empty on other systems.
package zombiegroup
