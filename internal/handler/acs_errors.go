package handler

import (
	"errors"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/service"
	"github.com/gofiber/fiber/v2"
)

func acsActionError(c *fiber.Ctx, err error) (bool, error) {
	switch {
	case errors.Is(err, service.ErrACSOwnership), errors.Is(err, service.ErrONTNotFound), errors.Is(err, service.ErrGenieACSDeviceNotFound):
		return true, c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Perangkat tidak ditemukan"})
	case errors.Is(err, genieacs.ErrAmbiguousDeviceSerial):
		return true, c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Identitas modem ambigu; periksa data perangkat sebelum mengirim perintah."})
	case errors.Is(err, service.ErrACSProvisionPending):
		return true, c.Status(fiber.StatusAccepted).JSON(fiber.Map{"status": "pending", "message": "Perintah menunggu konfirmasi perangkat"})
	case errors.Is(err, genieacs.ErrPendingTasks):
		return true, c.Status(fiber.StatusConflict).JSON(fiber.Map{"status": "pending", "error": "Perangkat masih mempunyai perintah tertunda. Tunggu sinkronisasi sebelum mengirim perubahan baru."})
	case errors.Is(err, service.ErrACSWANAmbiguous), errors.Is(err, service.ErrACSCredentialsMismatch), errors.Is(err, service.ErrONTSerialConflict), errors.Is(err, service.ErrONTAssignmentConflict):
		return true, c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, service.ErrACSInvalidQuery), errors.Is(err, service.ErrONTCustomerTenantMismatch), errors.Is(err, service.ErrONTInvalidSerial):
		return true, c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	return false, nil
}
