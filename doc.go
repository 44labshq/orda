// Package orda organizes a Go application into modules, and starts and stops
// them in the right order.
//
// # Modules
//
// A [Module] owns one part of the application, such as users or orders: its
// logic, its storage and its handlers. It registers a [Service] with what other
// modules may use, and keeps the rest to itself. A user module registers its
// service under the interface that it wants to share, with [As]:
//
//	func (m *Module) Register(deps *orda.Deps) error {
//		m.service = NewService(NewMemoryRepository())
//		return deps.Services.Register(m.service, orda.As[Service]())
//	}
//
// An order module that needs users imports the user module by name, and then
// gets that service from orda:
//
//	func (m *Module) Imports() []orda.ModuleName {
//		return []orda.ModuleName{user.Name}
//	}
//
//	func (m *Module) Init(_ context.Context, deps *orda.Deps) (err error) {
//		m.users, err = orda.GetService[user.Service](deps.Services)
//		return err
//	}
//
// A module only gets the services of modules that it imports itself. An import
// that no module matches, or modules that import each other in a circle, stop
// the application from starting.
//
// # Application services
//
// What every module may use, such as a database or a message broker, is
// registered on the [App] with [App.RegisterService]. A service that needs
// another one says so with [DependsOn], so that orda closes them in the right
// order.
//
// # Starting and stopping
//
// [App.Start] runs the application until its context is cancelled, [App.Stop] is
// called or a part of the application fails. It starts in this order:
//
//  1. orda calls Register on every module, and then Init on every module. A
//     module always comes after the modules that it imports.
//  2. Every [Transport] adds the modules' routes and opens its port.
//  3. The transports serve, and every module and application service that is a
//     [Runner] runs.
//
// It stops in the opposite order:
//
//  1. orda cancels the context of every Runner, and the transports finish the
//     requests that they're serving. After half of the shutdown time, they
//     cancel those that still run.
//  2. The modules stop, and then the application services. Each one stops before
//     those that it depends on.
//  3. The modules close, and then the application services, in the same order.
//     A service that is a [Finalizer] closes last.
//
// If something doesn't stop or close in time, orda leaves everything open that
// it may still use, and Start returns an error that matches
// [ErrShutdownIncomplete].
//
// A transport closes its port at once, but a load balancer goes on sending
// requests there until it notices. To lose none of them in a deploy, take the
// application out of the load balancer first, and stop it a few seconds later.
// In Kubernetes, a preStop hook that sleeps does this.
//
// orda calls these hooks on modules and application services, and not on the
// services that a module registers. What they need, the module does in its own
// Run, Stop, Health and Close.
//
// # Transports
//
// Package orda needs only the standard library. HTTP is in transport/http, with
// adapters for chi and gin, and gRPC is in transport/grpc. An application
// without a transport is a worker, which only runs its Runners.
//
// The orda command, in cmd/orda, creates projects and modules with this
// structure.
package orda
