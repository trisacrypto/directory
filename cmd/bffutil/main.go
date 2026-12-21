package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/auth0/go-auth0/management"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	"github.com/joho/godotenv"
	"github.com/trisacrypto/directory/pkg"
	"github.com/trisacrypto/directory/pkg/bff"
	"github.com/trisacrypto/directory/pkg/bff/auth"
	"github.com/trisacrypto/directory/pkg/bff/config"
	"github.com/trisacrypto/directory/pkg/bff/models/v1"
	"github.com/trisacrypto/directory/pkg/store"
	storeerrors "github.com/trisacrypto/directory/pkg/store/errors"
	"github.com/trisacrypto/directory/pkg/utils"
	"github.com/trisacrypto/directory/pkg/utils/logger"
	pb "github.com/trisacrypto/trisa/pkg/trisa/gds/models/v1beta1"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc/status"
)

var (
	db        store.Store
	mainnetDB store.Store
	testnetDB store.Store
	auth0     *management.Management
	conf      config.Config
)

func main() {
	// Load the dotenv file if it exists
	godotenv.Load()

	app := cli.NewApp()
	app.Name = "bffutil"
	app.Version = pkg.Version()
	app.Usage = "backend utilities for managing the BFF service and databases"
	app.Flags = []cli.Flag{}
	app.Commands = []*cli.Command{
		{
			Name:   "announcements:list",
			Usage:  "list announcements with their IDs from the bff database",
			Action: listAnnouncements,
			Before: connectDB,
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:    "since",
					Aliases: []string{"s"},
					Usage:   "list announcements in announcement months from this YYYY-MM through the current month",
					Value:   defaultAnnouncementSince(),
				},
			},
		},
		{
			Name:      "announcements:delete",
			Usage:     "delete announcements by ID from the bff database",
			ArgsUsage: "announcementID [announcementID ...]",
			Action:    deleteAnnouncements,
			Before:    connectDB,
			After:     closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:    "since",
					Aliases: []string{"s"},
					Usage:   "search announcement months from this YYYY-MM through the current month",
					Value:   defaultAnnouncementSince(),
				},
				&cli.BoolFlag{
					Name:    "force",
					Aliases: []string{"f"},
					Usage:   "delete without asking for confirmation",
				},
			},
		},
		{
			Name:   "orgs:list",
			Usage:  "list a summary of all organizations in the bff database",
			Action: listOrgs,
			Before: connectDB,
			After:  closeDB,
			Flags:  []cli.Flag{},
		},
		{
			Name:      "orgs:detail",
			Usage:     "list a summary of all organizations in the bff database",
			Action:    detailOrgs,
			ArgsUsage: "orgID [orgID ...]",
			Before:    connectDB,
			After:     closeDB,
			Flags:     []cli.Flag{},
		},
		{
			Name:   "orgs:missing",
			Usage:  "list GDS registrations that are missing organizations",
			Action: missingOrgs,
			Before: Before(loadConf, connectDB, connectGDSDatabases),
			After:  After(closeDB, closeGDSDatabases),
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "no-testnet",
					Aliases: []string{"T"},
					Usage:   "don't lookup TestNet registrations in report",
				},
				&cli.BoolFlag{
					Name:    "no-mainnet",
					Aliases: []string{"M"},
					Usage:   "don't lookup MainNet registrations in report",
				},
			},
		},
		{
			Name:   "orgs:create",
			Usage:  "create an organization from existing GDS records",
			Action: createOrgs,
			Before: Before(loadConf, connectDB, connectGDSDatabases, connectAuth0),
			After:  After(closeDB, closeGDSDatabases),
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:     "name",
					Aliases:  []string{"n"},
					Usage:    "the name of the organization to create",
					Required: true,
				},
				&cli.StringFlag{
					Name:     "domain",
					Aliases:  []string{"d"},
					Usage:    "the domain name of the organization",
					Required: true,
				},
				&cli.StringFlag{
					Name:    "testnet-id",
					Aliases: []string{"t"},
					Usage:   "the VASP ID of the TestNet record",
				},
				&cli.StringFlag{
					Name:    "mainnet-id",
					Aliases: []string{"m"},
					Usage:   "the VASP ID of the MainNet record",
				},
				&cli.StringFlag{
					Name:     "user",
					Aliases:  []string{"u"},
					Usage:    "the auth0 user ID to add as organization leader",
					Required: true,
				},
			},
		},
		{
			Name:      "orgs:update",
			Usage:     "update an organizations name and domain",
			Action:    updateOrgs,
			ArgsUsage: "orgID",
			Before:    connectDB,
			After:     closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:    "name",
					Aliases: []string{"n"},
					Usage:   "update the name of the organization",
				},
				&cli.StringFlag{
					Name:    "domain",
					Aliases: []string{"d"},
					Usage:   "update the domain of the organization",
				},
			},
		},
		{
			Name:      "orgs:rmsub",
			Usage:     "remove an organization's registration record for either testnet or mainnet",
			Action:    rmsubOrgs,
			ArgsUsage: "orgID",
			Before:    connectDB,
			After:     closeDB,
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "mainnet",
					Aliases: []string{"m"},
					Usage:   "delete mainnet registration record",
				},
				&cli.BoolFlag{
					Name:    "testnet",
					Aliases: []string{"t"},
					Usage:   "delete testnet registration record",
				},
				&cli.BoolFlag{
					Name:    "force",
					Aliases: []string{"f"},
					Usage:   "do not prompt to confirm operation",
				},
			},
		},
		{
			Name:      "orgs:delete",
			Usage:     "delete an organization and remove it from its users",
			Action:    deleteOrgs,
			ArgsUsage: "orgID",
			Before:    Before(loadConf, connectDB, connectAuth0),
			After:     closeDB,
			Flags:     []cli.Flag{},
		},
		{
			Name:   "orgs:cleanup",
			Usage:  "removes any organizations that have zero collaborators",
			Action: cleanupOrgs,
			Before: Before(loadConf, connectDB, connectAuth0),
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "force",
					Aliases: []string{"f"},
					Usage:   "do not prompt to confirm org delete",
				},
			},
		},
		{
			Name:   "registration:update",
			Usage:  "update the trisa testnet or mainnet registration details",
			Action: registrationUpdate,
			Before: connectDB,
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:     "org-id",
					Aliases:  []string{"org", "o"},
					Usage:    "the id of the organization to update",
					Required: true,
				},
				&cli.StringFlag{
					Name:     "network",
					Aliases:  []string{"n"},
					Usage:    "specify testnet or mainnet",
					Required: true,
				},
				&cli.StringFlag{
					Name:    "id",
					Aliases: []string{"i"},
					Usage:   "update the directory id of the registration",
				},
				&cli.StringFlag{
					Name:    "registered-directory",
					Aliases: []string{"d"},
					Usage:   "update the registered directory of the registration",
				},
				&cli.StringFlag{
					Name:    "common-name",
					Aliases: []string{"c"},
					Usage:   "update the common name of the registration",
				},
				&cli.TimestampFlag{
					Name:    "submitted",
					Aliases: []string{"s"},
					Usage:   "update the submitted timestamp of the registration",
					Layout:  time.RFC3339,
				},
			},
		},
		{
			Name:   "collabs:add",
			Usage:  "add a collaborator to an organization",
			Action: addCollab,
			Before: Before(loadConf, connectDB, connectAuth0),
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:     "org",
					Aliases:  []string{"o"},
					Usage:    "specify the organization id to add the collaborator to",
					Required: true,
				},
				&cli.StringFlag{
					Name:     "user",
					Aliases:  []string{"u"},
					Usage:    "specify the auth0 id of the user to make a collaborator",
					Required: true,
				},
			},
		},
		{
			Name:   "collabs:delete",
			Usage:  "remove a collaborator from an organization",
			Action: deleteCollab,
			Before: Before(loadConf, connectDB, connectAuth0),
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:     "org",
					Aliases:  []string{"o"},
					Usage:    "specify the organization id to remove the collaborator from",
					Required: true,
				},
				&cli.StringFlag{
					Name:     "user",
					Aliases:  []string{"u"},
					Usage:    "specify the auth0 id of the user to remove",
					Required: true,
				},
			},
		},
		{
			Name:   "collabs:export-emails",
			Usage:  "export email addresses from collaborators",
			Action: exportEmails,
			Before: connectDB,
			After:  closeDB,
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:    "out",
					Aliases: []string{"o"},
					Usage:   "path to write csv output to",
				},
			},
		},
		{
			Name:   "appdata:sortorgs",
			Usage:  "sort the organization list on each user's app_metadata",
			Action: sortAppdataOrgs,
			Before: Before(loadConf, connectAuth0),
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "dry-run",
					Aliases: []string{"d"},
					Usage:   "display user app_metadata changes without updating them",
				},
			},
		},
		{
			Name:   "appdata:dedupeorgs",
			Usage:  "remove duplicate organizations from a user's app_metadata",
			Action: dedupeAppdataOrgs,
			Before: Before(loadConf, connectAuth0),
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "dry-run",
					Aliases: []string{"d"},
					Usage:   "display user duplicate orgs without removing them",
				},
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(2)
	}
}

//===========================================================================
// Before/After CLI Commands
//===========================================================================

func loadConf(c *cli.Context) (err error) {
	// suppress zerolog output from the store
	logger.Discard()

	// Load the configuration from the environment
	if conf, err = config.New(); err != nil {
		return cli.Exit(err, 1)
	}
	conf.Database.ReindexOnBoot = false
	conf.ConsoleLog = false
	return nil
}

func connectDB(c *cli.Context) (err error) {
	if conf.IsZero() {
		if err = loadConf(c); err != nil {
			return err
		}
	}

	// Connect to the BFF main database
	if db, err = store.Open(conf.Database); err != nil {
		if serr, ok := status.FromError(err); ok {
			return cli.Exit(fmt.Errorf("could not open store: %s", serr.Message()), 1)
		}
		return cli.Exit(err, 1)
	}

	return nil
}

func connectAuth0(c *cli.Context) (err error) {
	if conf.IsZero() {
		if err = loadConf(c); err != nil {
			return err
		}
	}

	if auth0, err = auth.NewManagementClient(conf.Auth0); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func closeDB(c *cli.Context) (err error) {
	if err = db.Close(); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func connectGDSDatabases(c *cli.Context) (err error) {
	if conf.IsZero() {
		if err = loadConf(c); err != nil {
			return err
		}
	}

	// Connect to the GDS TestNet database
	if testnetDB, err = store.Open(conf.TestNet.Database); err != nil {
		if serr, ok := status.FromError(err); ok {
			return cli.Exit(fmt.Errorf("could not open testnet store: %s", serr.Message()), 1)
		}
		return cli.Exit(err, 1)
	}

	// Connect to the GDS MainNet database
	if mainnetDB, err = store.Open(conf.MainNet.Database); err != nil {
		if serr, ok := status.FromError(err); ok {
			return cli.Exit(fmt.Errorf("could not open mainnet store: %s", serr.Message()), 1)
		}
		return cli.Exit(err, 1)
	}

	return nil
}

func closeGDSDatabases(c *cli.Context) (err error) {
	if mainnetDB != nil {
		if dberr := mainnetDB.Close(); dberr != nil {
			err = multierror.Append(err, dberr)
		}
	}

	if testnetDB != nil {
		if dberr := testnetDB.Close(); dberr != nil {
			err = multierror.Append(err, dberr)
		}
	}

	return err
}

//===========================================================================
// CLI Commands
//===========================================================================

func listOrgs(c *cli.Context) (err error) {
	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	// Create organizations report
	orgs := make([]map[string]interface{}, 0)
	iter := db.ListOrganizations(ctx)
	defer iter.Release()
	for iter.Next() {
		var org *models.Organization
		if org, err = iter.Organization(); err != nil {
			return cli.Exit(err, 1)
		}

		item := make(map[string]interface{})
		item["id"] = org.Id
		item["name"] = org.ResolveName()
		item["domain"] = org.Domain
		item["created"] = org.Created
		item["modified"] = org.Modified
		item["nCollaborators"] = len(org.Collaborators)
		item["testnet"] = org.Testnet
		item["mainnet"] = org.Mainnet

		orgs = append(orgs, item)
	}

	if err = iter.Error(); err != nil {
		return cli.Exit(err, 1)
	}

	return printJSON(orgs)
}

func detailOrgs(c *cli.Context) (err error) {
	if c.NArg() == 0 {
		return cli.Exit("specify at least one organization ID", 1)
	}

	orgs := make([]*models.Organization, 0, c.NArg())
	for i := 0; i < c.NArg(); i++ {
		var org *models.Organization
		if org, err = GetOrg(c.Args().Get(i)); err != nil {
			return cli.Exit(err, 1)
		}
		orgs = append(orgs, org)
	}

	if len(orgs) == 1 {
		return printJSON(orgs[0])
	}
	return printJSON(orgs)
}

func missingOrgs(c *cli.Context) (err error) {
	if c.Bool("no-testnet") && c.Bool("no-mainnet") {
		return cli.Exit("no GDS networks specified to analyze", 0)
	}

	// Step one: compile all directory records from existing organizations
	testnet := make(map[string]struct{})
	mainnet := make(map[string]struct{})

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	orgs := db.ListOrganizations(ctx)
	defer orgs.Release()
	for orgs.Next() {
		var org *models.Organization
		if org, err = orgs.Organization(); err != nil {
			return cli.Exit(err, 1)
		}

		if org.Testnet != nil && org.Testnet.Id != "" {
			testnet[org.Testnet.Id] = struct{}{}
		}

		if org.Mainnet != nil && org.Mainnet.Id != "" {
			mainnet[org.Mainnet.Id] = struct{}{}
		}
	}

	if err = orgs.Error(); err != nil {
		return cli.Exit(err, 1)
	}

	// Step one and a half: create a CSV document to write records to
	writer := csv.NewWriter(os.Stdout)
	writer.Write([]string{"id", "name", "common name", "registered directory"})

	// Step two: loop through TestNet to see what registrations are missing
	if !c.Bool("no-testnet") {
		vasps := testnetDB.ListVASPs(ctx)
		defer vasps.Release()
		for vasps.Next() {
			var vasp *pb.VASP
			if vasp, err = vasps.VASP(); err != nil {
				return cli.Exit(err, 1)
			}

			if _, ok := testnet[vasp.Id]; !ok {
				name, _ := vasp.Name()
				row := []string{vasp.Id, name, vasp.CommonName, vasp.RegisteredDirectory}
				writer.Write(row)
			}
		}

		if err = vasps.Error(); err != nil {
			return cli.Exit(err, 1)
		}
	}

	// Step three: loop through MainNet to see what registrations are missing
	if !c.Bool("no-mainnet") {
		vasps := mainnetDB.ListVASPs(ctx)
		defer vasps.Release()
		for vasps.Next() {
			var vasp *pb.VASP
			if vasp, err = vasps.VASP(); err != nil {
				return cli.Exit(err, 1)
			}

			if _, ok := mainnet[vasp.Id]; !ok {
				name, _ := vasp.Name()
				row := []string{vasp.Id, name, vasp.CommonName, vasp.RegisteredDirectory}
				writer.Write(row)
			}
		}

		if err = vasps.Error(); err != nil {
			return cli.Exit(err, 1)
		}
	}

	writer.Flush()
	if err := writer.Error(); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func createOrgs(c *cli.Context) (err error) {
	var (
		mainnetVASP *pb.VASP
		testnetVASP *pb.VASP
		user        *management.User
		permissions *management.PermissionList
		appdata     *auth.AppMetadata
		username    string
		mainname    string
		testname    string
	)

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	if vaspID := c.String("mainnet-id"); vaspID != "" {
		if mainnetVASP, err = mainnetDB.RetrieveVASP(ctx, vaspID); err != nil {
			return cli.Exit(err, 1)
		}
		mainname, _ = mainnetVASP.Name()
		if mainname == "" {
			mainname = mainnetVASP.CommonName
		}
	} else {
		mainname = "N/A"
	}

	if vaspID := c.String("testnet-id"); vaspID != "" {
		if testnetVASP, err = testnetDB.RetrieveVASP(ctx, vaspID); err != nil {
			return cli.Exit(err, 1)
		}
		testname, _ = testnetVASP.Name()
		if testname == "" {
			testname = testnetVASP.CommonName
		}
	} else {
		testname = "N/A"
	}

	if user, err = auth0.User.Read(ctx, c.String("user")); err != nil {
		return cli.Exit(err, 1)
	}

	// Fetch the appdata and permissions of the user
	appdata = &auth.AppMetadata{}
	if err = appdata.Load(user.AppMetadata); err != nil {
		return cli.Exit(err, 1)
	}

	if permissions, err = auth0.User.Permissions(ctx, *user.ID); err != nil {
		return cli.Exit(err, 1)
	}

	if !HasPermission(auth.SwitchOrganizations, permissions) {
		return cli.Exit("the user must be a TSP user", 1)
	}

	// Ask if we should proceed
	username, _ = auth.UserDisplayName(user)
	if !askForConfirmation(fmt.Sprintf("create org for TestNet: %s and MainNet: %s records with user %s?", testname, mainname, username)) {
		return cli.Exit("canceled at request of user", 0)
	}

	// Create new organization record
	org := &models.Organization{
		Name:      c.String("name"),
		Domain:    c.String("domain"),
		CreatedBy: "support@rotational.io",
	}

	if org.Domain, err = bff.NormalizeDomain(org.Domain); err != nil {
		return cli.Exit(err, 1)
	}

	if err = bff.ValidateDomain(org.Domain); err != nil {
		return cli.Exit(err, 1)
	}

	// TODO: Check for duplicate domains

	// Add the user as a collaborator to the organization
	// NOTE: expecting the user to be a TSP so no roles are modified
	collaborator := &models.Collaborator{
		Email:    *user.Email,
		UserId:   *user.ID,
		Verified: *user.EmailVerified,
	}

	if err = org.AddCollaborator(collaborator); err != nil {
		return cli.Exit(err, 1)
	}

	// Add the directory records
	if mainnetVASP != nil {
		org.Mainnet = &models.DirectoryRecord{
			Id:                  mainnetVASP.Id,
			RegisteredDirectory: mainnetVASP.RegisteredDirectory,
			CommonName:          mainnetVASP.CommonName,
			Submitted:           mainnetVASP.FirstListed,
		}
	}

	if testnetVASP != nil {
		org.Testnet = &models.DirectoryRecord{
			Id:                  testnetVASP.Id,
			RegisteredDirectory: testnetVASP.RegisteredDirectory,
			CommonName:          testnetVASP.CommonName,
			Submitted:           testnetVASP.FirstListed,
		}
	}

	// Create the registration form
	var vasp *pb.VASP
	if mainnetVASP != nil {
		vasp = mainnetVASP
	} else if testnetVASP != nil {
		vasp = testnetVASP
	}

	if vasp != nil {
		reg := models.NewRegisterForm()
		reg.Website = vasp.Website
		reg.BusinessCategory = vasp.BusinessCategory
		reg.VaspCategories = vasp.VaspCategories
		reg.EstablishedOn = vasp.EstablishedOn
		reg.OrganizationName = org.Name
		reg.Entity = vasp.Entity
		reg.Contacts = vasp.Contacts
		reg.Trixo = vasp.Trixo

		if mainnetVASP != nil {
			reg.Mainnet = &models.NetworkDetails{
				CommonName: mainnetVASP.CommonName,
				Endpoint:   mainnetVASP.TrisaEndpoint,
			}
		}

		if testnetVASP != nil {
			reg.Testnet = &models.NetworkDetails{
				CommonName: testnetVASP.CommonName,
				Endpoint:   testnetVASP.TrisaEndpoint,
			}
		}

		reg.State.Current = 6
		reg.State.ReadyToSubmit = reg.ReadyToSubmit("all")
		reg.State.Started = vasp.FirstListed
		reg.State.Steps = []*models.FormStep{
			{Key: 1, Status: "done"},
			{Key: 2, Status: "done"},
			{Key: 3, Status: "done"},
			{Key: 4, Status: "done"},
			{Key: 5, Status: "done"},
			{Key: 6, Status: "done"},
		}

		org.Registration = reg
	} else {
		org.Registration = models.NewRegisterForm()
	}

	// Create the organization
	if _, err = db.CreateOrganization(ctx, org); err != nil {
		return cli.Exit(err, 1)
	}

	// Add the user to the organization
	appdata.AddOrganization(org.Id)
	if err = SaveAppMetadata(ctx, *user.ID, *appdata); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func updateOrgs(c *cli.Context) (err error) {
	if c.NArg() != 1 {
		if c.NArg() == 0 {
			return cli.Exit("specify an orgID to update", 1)
		}
		return cli.Exit("can only update one organization at a time", 1)
	}

	if c.String("name") == "" && c.String("domain") == "" {
		return cli.Exit("specify name or domain to update", 1)
	}

	var org *models.Organization
	if org, err = GetOrg(c.Args().Get(0)); err != nil {
		return cli.Exit(err, 1)
	}

	save := false
	if name := c.String("name"); name != "" && name != org.Name {
		org.Name = name
		save = true
	}

	if domain := c.String("domain"); domain != "" && domain != org.Domain {
		org.Domain = domain
		save = true
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	if save {
		if err = db.UpdateOrganization(ctx, org); err != nil {
			return cli.Exit(err, 1)
		}
	} else {
		fmt.Println("no changes made to organization")
	}
	return nil
}

func rmsubOrgs(c *cli.Context) (err error) {
	if c.NArg() != 1 {
		if c.NArg() == 0 {
			return cli.Exit("specify an orgID to modify", 1)
		}
		return cli.Exit("can only modify one organization at a time", 1)
	}

	mainnet := c.Bool("mainnet")
	testnet := c.Bool("testnet")

	if !mainnet && !testnet {
		return cli.Exit("specify either mainnet, testnet, or both to remove submission for", 1)
	}

	var org *models.Organization
	if org, err = GetOrg(c.Args().Get(0)); err != nil {
		return cli.Exit(err, 1)
	}

	save := false

	if mainnet {
		if org.Mainnet != nil {
			// Prompt for confirmation to delete
			if !c.Bool("force") && !askForConfirmation(fmt.Sprintf("delete mainnet registration from %s?", org.ResolveName())) {
				return cli.Exit("operation cancelled by user", 0)
			}
			org.Mainnet = nil
			save = true
		} else {
			fmt.Println("organization has no mainnet submission")
		}
	}

	if testnet {
		if org.Testnet != nil {
			// Prompt for confirmation to delete
			if !c.Bool("force") && !askForConfirmation(fmt.Sprintf("delete testnet registration from %s?", org.ResolveName())) {
				return cli.Exit("operation cancelled by user", 0)
			}
			org.Testnet = nil
			save = true
		} else {
			fmt.Println("organization has no testnet submission")
		}
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	if save {
		if err = db.UpdateOrganization(ctx, org); err != nil {
			return cli.Exit(err, 1)
		}
	}
	return nil
}

func deleteOrgs(c *cli.Context) (err error) {
	if c.NArg() != 1 {
		if c.NArg() == 0 {
			return cli.Exit("specify an orgID to delete", 1)
		}
		return cli.Exit("can only delete one organization at a time", 1)
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	var org *models.Organization
	if org, err = GetOrg(c.Args().Get(0)); err != nil {
		return cli.Exit(err, 1)
	}

	// Fetch collaborator auth0 appdata and verify that all collaborators are part of
	// at least one additional organization besides the one being deleted.
	appdata := make(map[string]*auth.AppMetadata)
	for _, collaborator := range org.Collaborators {
		if collaborator.UserId == "" {
			// Invited user who hasn't joined yet
			continue
		}

		var user *management.User
		if user, err = auth0.User.Read(ctx, collaborator.UserId); err != nil {
			return cli.Exit(fmt.Errorf("could not fetch user for %s", collaborator.Email), 1)
		}

		meta := &auth.AppMetadata{}
		if err = meta.Load(user.AppMetadata); err != nil {
			return cli.Exit(fmt.Errorf("could not load app metadata for %s", collaborator.Email), 1)
		}

		// Check to make sure the orgID isn't the only org the user belongs to.
		uorgs := make(map[string]struct{})
		for _, uorg := range meta.Organizations {
			if uorg != org.Id {
				uorgs[uorg] = struct{}{}
			}
		}

		if len(uorgs) == 0 {
			if !askForConfirmation(fmt.Sprintf("user %s only belongs to this organization, a new organization will be created the next time they login, continue?", collaborator.Email)) {
				return cli.Exit("operation cancelled by user", 0)
			}
		}

		fmt.Printf("%s will be removed from organization\n", collaborator.Email)
		appdata[collaborator.UserId] = meta
	}

	// Prompt for confirmation to delete
	if !askForConfirmation(fmt.Sprintf("delete %s with %d collaborators?", org.ResolveName(), len(org.Collaborators))) {
		return cli.Exit("operation cancelled by user", 0)
	}

	// Remove the organization from all of the collaborators
	for uid, umeta := range appdata {
		umeta.RemoveOrganization(org.Id)
		if umeta.OrgID == org.Id {
			if len(umeta.Organizations) > 0 {
				umeta.OrgID = umeta.Organizations[0]
			} else {
				umeta.OrgID = ""
			}
		}

		if err = SaveAppMetadata(ctx, uid, *umeta); err != nil {
			return cli.Exit(err, 1)
		}
	}

	// Last step: delete the organization from the database
	if err = db.DeleteOrganization(ctx, org.UUID()); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func registrationUpdate(c *cli.Context) (err error) {
	var orgID string
	if orgID = c.String("org-id"); orgID == "" {
		return cli.Exit("org-id is required", 1)
	}

	var org *models.Organization
	if org, err = GetOrg(orgID); err != nil {
		return cli.Exit(err, 1)
	}

	network := strings.ToLower(c.String("network"))

	var record *models.DirectoryRecord
	switch network {
	case "test", "testnet", "t":
		if org.Testnet == nil {
			org.Testnet = &models.DirectoryRecord{}
		}
		record = org.Testnet
	case "main", "mainnet", "m":
		if org.Mainnet == nil {
			org.Mainnet = &models.DirectoryRecord{}
		}
		record = org.Mainnet
	default:
		return cli.Exit(fmt.Errorf("unknown network type %q", network), 1)
	}

	updated := false

	if id := c.String("id"); id != "" {
		record.Id = id
		updated = true
	}

	if registeredDirectory := c.String("registered-directory"); registeredDirectory != "" {
		record.RegisteredDirectory = registeredDirectory
		updated = true
	}

	if commonName := c.String("common-name"); commonName != "" {
		record.CommonName = commonName
		updated = true
	}

	if submitted := c.Timestamp("submitted"); submitted != nil && !submitted.IsZero() {
		record.Submitted = submitted.Format(time.RFC3339)
		updated = true
	}

	if !updated {
		return cli.Exit("no updates specified", 1)
	}

	if err = db.UpdateOrganization(context.Background(), org); err != nil {
		return cli.Exit(err, 1)
	}

	fmt.Printf("updated %s registration record for %s (%s)\n", network, org.Name, org.Domain)
	return nil
}

func cleanupOrgs(c *cli.Context) (err error) {
	orgsDeleted := 0
	force := c.Bool("force")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	iter := db.ListOrganizations(ctx)
	defer iter.Release()
	for iter.Next() {
		var org *models.Organization
		if org, err = iter.Organization(); err != nil {
			return cli.Exit(err, 1)
		}

		// Resolve the collaborators
		edited := false
		collabs := make(map[string]*models.Collaborator, len(org.Collaborators))
		for uid, collaborator := range org.Collaborators {
			if collaborator.UserId == "" {
				fmt.Printf("org %s (%s) has collaborator (bff id %s) with missing user id\n", org.ResolveName(), org.Id, uid)
				continue
			}

			var user *management.User
			if user, err = auth0.User.Read(ctx, collaborator.UserId); err != nil {
				fmt.Printf("could not get user details for %q: %s\n", collaborator.UserId, err)
				continue
			}

			appdata := &auth.AppMetadata{}
			if err = appdata.Load(user.AppMetadata); err != nil {
				return cli.Exit(fmt.Errorf("could not load app metadata: %w", err), 1)
			}

			if !UserBelongsToOrg(org.Id, appdata) {
				edited = true
			} else {
				collabs[uid] = collaborator
			}
		}

		// If changes have been made, update the organization
		if edited {
			if !force && !askForConfirmation(fmt.Sprintf("org %s has been updated from %d collaborators to %d collaborators, update?", org.ResolveName(), len(org.Collaborators), len(collabs))) {
				continue
			}

			org.Collaborators = collabs
			if err = db.UpdateOrganization(ctx, org); err != nil {
				return cli.Exit(fmt.Errorf("could not update org %s: %w", org.ResolveName(), err), 1)
			}
		}

		if len(org.Collaborators) == 0 {
			if !force && !askForConfirmation(fmt.Sprintf("org %s has 0 collaborators, delete?", org.ResolveName())) {
				continue
			}

			if err = db.DeleteOrganization(ctx, org.UUID()); err != nil {
				return cli.Exit(fmt.Errorf("could not delete %s: %w", org.ResolveName(), err), 1)
			}
			orgsDeleted++
		}
	}

	if err = iter.Error(); err != nil {
		return cli.Exit(err, 1)
	}

	fmt.Printf("deleted %d organizations\n", orgsDeleted)
	return nil
}

func addCollab(c *cli.Context) (err error) {
	// Collect the organization from the database
	var org *models.Organization
	if org, err = GetOrg(c.String("org")); err != nil {
		return cli.Exit(err, 1)
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	// Fetch the user from auth0.
	var user *management.User
	if user, err = auth0.User.Read(ctx, c.String("user")); err != nil {
		return cli.Exit(err, 1)
	}

	// Get the user appdata, roles, and permissions
	appdata := &auth.AppMetadata{}
	if err = appdata.Load(user.AppMetadata); err != nil {
		return cli.Exit(err, 1)
	}

	var roles *management.RoleList
	if roles, err = auth0.User.Roles(ctx, *user.ID); err != nil {
		return cli.Exit(err, 1)
	}

	var permissions *management.PermissionList
	if permissions, err = auth0.User.Permissions(ctx, *user.ID); err != nil {
		return cli.Exit(err, 1)
	}

	// Check if the user is already in the organization
	if appdata.OrgID == org.Id {
		return cli.Exit("user is already a collaborator in this organization", 0)
	}

	// Ask if we should proceed
	username, _ := auth.UserDisplayName(user)
	fmt.Printf("User %s (%s, switch_organizations=%t) has appdata.OrgID %q\n", username, StringifyRoles(roles), HasPermission(auth.SwitchOrganizations, permissions), appdata.OrgID)
	if !askForConfirmation(fmt.Sprintf("add user %q to organization %q?", username, org.ResolveName())) {
		return cli.Exit("canceled at request of user", 0)
	}

	// Add the user to the new organization
	collaborator := &models.Collaborator{
		Email:    *user.Email,
		UserId:   *user.ID,
		Verified: *user.EmailVerified,
	}

	if err = org.AddCollaborator(collaborator); err != nil {
		return cli.Exit(err, 1)
	}

	if err = db.UpdateOrganization(ctx, org); err != nil {
		return cli.Exit(fmt.Errorf("could not update organization: %w", err), 1)
	}

	if HasPermission(auth.SwitchOrganizations, permissions) {
		// If the user has the switch organizations permission then we just add them to
		// the new organization but do not remove them from the old organization
		appdata.AddOrganization(org.Id)
	} else {
		// If the user does not have the switch organizations permission, remove them
		// from their current organization and add them to the new organization.
		if appdata.OrgID != "" {
			var curOrg *models.Organization
			if curOrg, err = GetOrg(appdata.OrgID); err != nil {
				return cli.Exit(err, 1)
			}

			curOrg.DeleteCollaborator(*user.Email)

			if len(curOrg.Collaborators) == 0 {
				// If there are no more collaborators in the current org, delete it.
				if err = db.DeleteOrganization(ctx, curOrg.UUID()); err != nil {
					return cli.Exit(fmt.Errorf("could not delete user's current organization: %w", err), 1)
				}
			} else {
				if err = db.UpdateOrganization(ctx, curOrg); err != nil {
					return cli.Exit(fmt.Errorf("could not update user's current organization: %w", err), 1)
				}
			}
		}
	}

	// Update user's app metadata to reflect the user's currently selected organization.
	appdata.UpdateOrganization(org)
	if err = SaveAppMetadata(ctx, *user.ID, *appdata); err != nil {
		return cli.Exit(err, 1)
	}
	return nil
}

func deleteCollab(c *cli.Context) (err error) {
	// Collect the organization from the database
	var org *models.Organization
	if org, err = GetOrg(c.String("org")); err != nil {
		return cli.Exit(err, 1)
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	// Fetch the user from auth0.
	var user *management.User
	if user, err = auth0.User.Read(ctx, c.String("user")); err != nil {
		return cli.Exit(err, 1)
	}

	// Get the user appdata, roles, and permissions
	appdata := &auth.AppMetadata{}
	if err = appdata.Load(user.AppMetadata); err != nil {
		return cli.Exit(err, 1)
	}

	var roles *management.RoleList
	if roles, err = auth0.User.Roles(ctx, *user.ID); err != nil {
		return cli.Exit(err, 1)
	}

	var permissions *management.PermissionList
	if permissions, err = auth0.User.Permissions(ctx, *user.ID); err != nil {
		return cli.Exit(err, 1)
	}

	if !HasPermission(auth.SwitchOrganizations, permissions) {
		return cli.Exit("cannot remove a collaborator without TRISA Service Provider role", 1)
	}

	if len(appdata.Organizations) < 2 {
		return cli.Exit("cannot remove collaborator without another organization to fall back on", 1)
	}

	// Ask if we should proceed
	username, _ := auth.UserDisplayName(user)
	fmt.Printf("User %s (%s, switch_organizations=%t) has appdata.OrgID %q\n", username, StringifyRoles(roles), HasPermission(auth.SwitchOrganizations, permissions), appdata.OrgID)
	if !askForConfirmation(fmt.Sprintf("remove user %q from organization %q?", username, org.ResolveName())) {
		return cli.Exit("canceled at request of user", 0)
	}

	// Remove collaborator from the organization (won't error if not exists)
	org.DeleteCollaborator(*user.Email)
	if err = db.UpdateOrganization(ctx, org); err != nil {
		return cli.Exit(fmt.Errorf("could not update organization: %w", err), 1)
	}

	appdata.RemoveOrganization(org.Id)
	if appdata.OrgID == org.Id {
		appdata.OrgID = appdata.Organizations[0]
	}

	if err = SaveAppMetadata(ctx, *user.ID, *appdata); err != nil {
		return cli.Exit(err, 1)
	}

	return nil
}

func exportEmails(c *cli.Context) (err error) {
	var o io.Writer
	if out := c.String("out"); out != "" {
		var f *os.File
		if f, err = os.Create(out); err != nil {
			return cli.Exit(fmt.Errorf("could not open %s: %w", out, err), 1)
		}
		defer f.Close()
		o = f
	} else {
		o = os.Stdout
	}

	writer := csv.NewWriter(o)
	writer.Write([]string{"org", "name", "email", "auth0"})

	seen := make(map[string]struct{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	iter := db.ListOrganizations(ctx)
	defer iter.Release()
	for iter.Next() {
		var org *models.Organization
		if org, err = iter.Organization(); err != nil {
			return cli.Exit(err, 1)
		}

		for _, collab := range org.Collaborators {
			// Deduplication - ignore names/emails we've already seen
			hash := StringHash(collab.Name, collab.Email)
			if _, ok := seen[hash]; ok {
				continue
			}

			row := []string{org.ResolveName(), collab.Name, collab.Email, collab.UserId}
			if err = writer.Write(row); err != nil {
				return cli.Exit(err, 1)
			}

			// Track which names/emails we've already written
			seen[hash] = struct{}{}
		}
	}

	if err = iter.Error(); err != nil {
		return cli.Exit(err, 1)
	}

	writer.Flush()
	return nil
}

func sortAppdataOrgs(c *cli.Context) (err error) {
	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	// Get all users in the tenant
	var users *management.UserList
	if users, err = auth0.User.List(ctx); err != nil {
		return cli.Exit(err, 1)
	}

	// Recreate the org list for each user
	var updated int
	for _, user := range users.Users {
		appdata := &auth.AppMetadata{}
		if err = appdata.Load(user.AppMetadata); err != nil {
			return cli.Exit(err, 1)
		}

		// Get the user's current org list
		orgs := appdata.GetOrganizations()
		if len(orgs) == 0 {
			continue
		}

		fmt.Printf("current org list for user %s (%s): %v\n", *user.Email, *user.ID, orgs)

		// Create the sorted list, using the internal method which ensures that the
		// organizations are sorted in the intended order
		appdata.Organizations = []string{}
		for _, org := range orgs {
			appdata.AddOrganization(org)
		}
		fmt.Printf("sorted org list for user %s (%s): %v\n", *user.Email, *user.ID, appdata.GetOrganizations())

		// Update the user's app metadata on the Auth0 tenant
		if !c.Bool("dry-run") {
			if err = SaveAppMetadata(ctx, *user.ID, *appdata); err != nil {
				return cli.Exit(err, 1)
			}
			fmt.Printf("updated app metadata for user %s (%s)\n", *user.Email, *user.ID)
			updated++
		}

		fmt.Println()
	}

	fmt.Printf("updated app metadata for %d users\n", updated)

	return nil
}

func dedupeAppdataOrgs(c *cli.Context) (err error) {
	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	// Get all users in the tenant
	var users *management.UserList
	if users, err = auth0.User.List(ctx); err != nil {
		return cli.Exit(err, 1)
	}

	// Recreate org list for each user
	for _, user := range users.Users {
		appdata := &auth.AppMetadata{}
		if err = appdata.Load(user.AppMetadata); err != nil {
			return cli.Exit(err, 1)
		}

		// Get the user's current org list
		orgs := appdata.GetOrganizations()
		if len(orgs) == 0 {
			continue
		}

		// Check for duplicate orgs and remove them
		seen := make(map[string]struct{})
		appdata.Organizations = []string{}
		for _, org := range orgs {
			if _, ok := seen[org]; !ok {
				seen[org] = struct{}{}
				appdata.Organizations = append(appdata.Organizations, org)
			} else {
				fmt.Printf("found duplicate org %q from user %s (%s)\n", org, *user.Email, *user.ID)
			}
		}

		fmt.Printf("current org list for user %s (%s): %v\n", *user.Email, *user.ID, appdata.Organizations)

		if !c.Bool("dry-run") {
			if err = SaveAppMetadata(ctx, *user.ID, *appdata); err != nil {
				return cli.Exit(err, 1)
			}
		}
	}

	return nil
}

//===========================================================================
// Announcement Commands
//===========================================================================

// defaultAnnouncementSince returns the announcement month twelve months ago.
func defaultAnnouncementSince() string {
	return time.Now().UTC().AddDate(-1, 0, 0).Format(models.MonthLayout)
}

// retrieveAnnouncementMonths returns the announcement months from the since month
// (YYYY-MM) through the current month, newest first, skipping months with no records.
func retrieveAnnouncementMonths(since string) (crates []*models.AnnouncementMonth, err error) {
	var start time.Time
	if start, err = time.Parse(models.MonthLayout, since); err != nil {
		return nil, fmt.Errorf("invalid --since month %q, expected YYYY-MM: %w", since, err)
	}

	now := time.Now().UTC()
	for month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC); !month.Before(start); month = month.AddDate(0, -1, 0) {
		ctx, cancel := utils.WithDeadline(context.Background())
		var crate *models.AnnouncementMonth
		crate, err = db.RetrieveAnnouncementMonth(ctx, month.Format(models.MonthLayout))
		cancel()

		switch {
		case errors.Is(err, storeerrors.ErrEntityNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("could not retrieve announcement month %s: %w", month.Format(models.MonthLayout), err)
		}
		crates = append(crates, crate)
	}
	return crates, nil
}

func listAnnouncements(c *cli.Context) (err error) {
	var crates []*models.AnnouncementMonth
	if crates, err = retrieveAnnouncementMonths(c.String("since")); err != nil {
		return cli.Exit(err, 1)
	}

	fmt.Printf("%-27s  %-10s  %-20s  %s\n", "ID", "POST DATE", "AUTHOR", "TITLE")
	var count int
	for _, crate := range crates {
		for _, post := range crate.Announcements {
			fmt.Printf("%-27s  %-10s  %-20s  %s\n", post.Id, post.PostDate, post.Author, post.Title)
			count++
		}
	}
	fmt.Printf("\n%d announcement(s) since %s\n", count, c.String("since"))
	return nil
}

func deleteAnnouncements(c *cli.Context) (err error) {
	if c.NArg() == 0 {
		return cli.Exit("specify one or more announcement IDs to delete", 1)
	}

	// Collect the requested IDs, keeping track of which ones are found
	ids := make(map[string]struct{}, c.NArg())
	for _, id := range c.Args().Slice() {
		ids[id] = struct{}{}
	}
	found := make(map[string]struct{}, len(ids))

	var crates []*models.AnnouncementMonth
	if crates, err = retrieveAnnouncementMonths(c.String("since")); err != nil {
		return cli.Exit(err, 1)
	}

	var deleted int
	for _, crate := range crates {
		var kept []*models.Announcement
		changed := false

		for _, post := range crate.Announcements {
			if _, ok := ids[post.Id]; !ok {
				kept = append(kept, post)
				continue
			}
			found[post.Id] = struct{}{}

			fmt.Printf("%s  %s  %s  %q\n", post.Id, post.PostDate, post.Author, post.Title)
			if !c.Bool("force") && !askForConfirmation("delete this announcement?") {
				kept = append(kept, post)
				continue
			}

			changed = true
			deleted++
		}

		if !changed {
			continue
		}

		ctx, cancel := utils.WithDeadline(context.Background())
		if len(kept) == 0 {
			err = db.DeleteAnnouncementMonth(ctx, crate.Date)
		} else {
			crate.Announcements = kept
			crate.Modified = time.Now().UTC().Format(time.RFC3339Nano)
			err = db.UpdateAnnouncementMonth(ctx, crate)
		}
		cancel()

		if err != nil {
			return cli.Exit(fmt.Errorf("could not save announcement month %s: %w", crate.Date, err), 1)
		}
	}

	for id := range ids {
		if _, ok := found[id]; !ok {
			fmt.Fprintf(os.Stderr, "warning: announcement %s not found since %s\n", id, c.String("since"))
		}
	}

	fmt.Printf("deleted %d announcement(s)\n", deleted)
	return nil
}

//===========================================================================
// Helper Functions
//===========================================================================

func printJSON(msg interface{}) (err error) {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(msg); err != nil {
		return cli.Exit(err, 1)
	}
	fmt.Println("")
	return nil
}

func askForConfirmation(s string) bool {
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Printf("%s [y/n]: ", s)

		response, err := reader.ReadString('\n')
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not interpret response: %s", err)
			os.Exit(1)
		}

		response = strings.ToLower(strings.TrimSpace(response))

		if response == "y" || response == "yes" {
			return true
		} else if response == "n" || response == "no" {
			return false
		}
	}
}

func GetOrg(id string) (_ *models.Organization, err error) {
	var orgID uuid.UUID
	if orgID, err = models.ParseOrgID(id); err != nil {
		return nil, err
	}

	ctx, cancel := utils.WithDeadline(context.Background())
	defer cancel()

	var org *models.Organization
	if org, err = db.RetrieveOrganization(ctx, orgID); err != nil {
		return nil, err
	}
	return org, nil
}

func Before(funcs ...cli.BeforeFunc) cli.BeforeFunc {
	return func(c *cli.Context) error {
		for _, f := range funcs {
			if err := f(c); err != nil {
				return err
			}
		}
		return nil
	}
}

func After(funcs ...cli.AfterFunc) cli.AfterFunc {
	return func(c *cli.Context) error {
		for _, f := range funcs {
			if err := f(c); err != nil {
				return err
			}
		}
		return nil
	}
}

func StringifyRoles(roles *management.RoleList) string {
	switch roles.Total {
	case 0:
		return "no roles"
	case 1:
		return fmt.Sprintf("role %s", roles.Roles[0].GetName())
	default:
		names := make([]string, 0, roles.Total)
		for _, role := range roles.Roles {
			names = append(names, role.GetName())
		}
		return fmt.Sprintf("roles %s", strings.Join(names, ", "))
	}
}

func HasPermission(perm string, permissions *management.PermissionList) bool {
	for _, permission := range permissions.Permissions {
		if permission.GetName() == perm {
			return true
		}
	}
	return false
}

func SaveAppMetadata(ctx context.Context, uid string, appdata auth.AppMetadata) (err error) {
	// Create a blank user with no data but the app data
	user := &management.User{}
	if user.AppMetadata, err = appdata.Dump(); err != nil {
		return err
	}

	if err = auth0.User.Update(ctx, uid, user); err != nil {
		return err
	}
	return nil
}

func UserBelongsToOrg(orgID string, appdata *auth.AppMetadata) bool {
	for _, id := range appdata.Organizations {
		if id == orgID {
			return true
		}
	}

	return appdata.OrgID == orgID
}

func StringHash(strs ...string) string {
	hash := sha256.New()
	for _, s := range strs {
		s = strings.TrimSpace(strings.ToLower(s))
		hash.Write([]byte(s))
	}

	return base64.RawStdEncoding.EncodeToString(hash.Sum(nil))
}
